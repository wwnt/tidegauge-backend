package project

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestLifecyclePhasesAndLIFOOrder(t *testing.T) {
	lc := NewLifecycle(context.Background())

	var mu sync.Mutex
	var events []string
	record := func(ev string) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	}

	lc.OnCleanup("db", func(context.Context) error {
		record("cleanup:db")
		return nil
	})
	lc.OnCleanup("chip", func(context.Context) error {
		record("cleanup:chip")
		return nil
	})

	started := make(chan struct{})
	lc.Go("worker", func(ctx context.Context) {
		close(started)
		<-ctx.Done()
		record("task:worker:exit")
	})
	<-started

	lc.OnStop("cron", func(context.Context) error {
		record("stop:cron")
		return nil
	})
	lc.OnStop("http", func(context.Context) error {
		record("stop:http")
		return nil
	})

	require.NoError(t, lc.Shutdown(context.Background()))
	require.Equal(t, []string{
		"stop:http",
		"stop:cron",
		"task:worker:exit",
		"cleanup:chip",
		"cleanup:db",
	}, events)

	// Second Shutdown call must be a no-op (idempotent).
	require.NoError(t, lc.Shutdown(context.Background()))
	require.Len(t, events, 5)
}

func TestLifecyclePanicAndErrorIsolation(t *testing.T) {
	lc := NewLifecycle(context.Background())

	dbClosed := false
	lc.OnCleanup("db", func(context.Context) error {
		dbClosed = true
		return nil
	})
	lc.OnCleanup("panicking-resource", func(context.Context) error {
		panic("boom")
	})
	lc.OnStop("failing-stop", func(context.Context) error {
		return errors.New("stop failed")
	})

	err := lc.Shutdown(context.Background())
	require.Error(t, err)
	require.ErrorContains(t, err, "stop failed")
	require.ErrorContains(t, err, "panic: boom")
	require.True(t, dbClosed, "cleanup hooks after a panicking hook must still run")
}

func TestLifecycleShutdownTimeoutStillRunsCleanup(t *testing.T) {
	lc := NewLifecycle(context.Background())

	unblock := make(chan struct{})
	defer close(unblock)

	lc.Go("stuck-worker", func(context.Context) {
		<-unblock
	})

	cleaned := false
	lc.OnCleanup("db", func(context.Context) error {
		cleaned = true
		return nil
	})

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()

	err := lc.Shutdown(ctx)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.True(t, cleaned)
}

func TestLifecycleConcurrentRegistrationDuringShutdown(t *testing.T) {
	lc := NewLifecycle(context.Background())

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			lc.OnStop("s", func(context.Context) error { return nil })
			lc.OnCleanup("c", func(context.Context) error { return nil })
			lc.Go("w", func(ctx context.Context) { <-ctx.Done() })
		}()
	}

	require.NoError(t, lc.Shutdown(context.Background()))
	wg.Wait()
}

func TestStartHeartbeatCleanAndAborted(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lastActive")

	// Fresh start should not trigger onAborted, and clean shutdown removes the file.
	lc1 := NewLifecycle(context.Background())
	abortedCalled := false
	require.NoError(t, StartHeartbeat(lc1, path, 20*time.Millisecond, func(time.Time) {
		abortedCalled = true
	}))
	require.False(t, abortedCalled)
	_, err := os.Stat(path)
	require.NoError(t, err)

	require.NoError(t, lc1.Shutdown(context.Background()))
	_, err = os.Stat(path)
	require.True(t, os.IsNotExist(err))

	// Simulated crash: existing file triggers onAborted with recorded timestamp.
	want := time.Unix(1700000000, 0)
	require.NoError(t, os.WriteFile(path, []byte("1700000000"), 0644))

	lc2 := NewLifecycle(context.Background())
	var got time.Time
	require.NoError(t, StartHeartbeat(lc2, path, 20*time.Millisecond, func(ts time.Time) {
		got = ts
	}))
	require.Equal(t, want, got)
	require.NoError(t, lc2.Shutdown(context.Background()))

	// Corrupt/empty file triggers onAborted with zero time without failing startup.
	require.NoError(t, os.WriteFile(path, []byte(""), 0644))
	lc3 := NewLifecycle(context.Background())
	got = time.Now()
	require.NoError(t, StartHeartbeat(lc3, path, 20*time.Millisecond, func(ts time.Time) {
		got = ts
	}))
	require.True(t, got.IsZero())
	require.NoError(t, lc3.Shutdown(context.Background()))
}
