package project

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"
)

type shutdownPhase int

const (
	phaseRunning shutdownPhase = iota
	phaseStopping
	phaseWaiting
	phaseCleanup
	phaseDone
)

type namedHook struct {
	name string
	fn   func(context.Context) error
}

// Lifecycle coordinates background tasks and three-phase graceful shutdown
// for a service instance without process-global mutable state:
//
//  1. OnStop hooks run in LIFO order to stop external ingress and producers
//     (HTTP servers, listeners, cron schedulers, GPIO event lines).
//  2. The lifecycle context is cancelled and all Go tasks are awaited until
//     they exit or the shutdown context expires.
//  3. OnCleanup hooks run in LIFO order to close underlying shared resources
//     (hardware chips/buses, files, database pools).
type Lifecycle struct {
	ctx    context.Context
	cancel context.CancelFunc

	mu           sync.Mutex
	phase        shutdownPhase
	stopHooks    []namedHook
	cleanupHooks []namedHook

	wg          sync.WaitGroup
	once        sync.Once
	shutdownErr error
}

// NewLifecycle creates a Lifecycle whose Context derives from parent.
func NewLifecycle(parent context.Context) *Lifecycle {
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancel(parent)
	return &Lifecycle{
		ctx:    ctx,
		cancel: cancel,
	}
}

// Context returns the context cancelled during phase 2 of Shutdown.
func (l *Lifecycle) Context() context.Context {
	return l.ctx
}

// Go starts a tracked background goroutine bound to the lifecycle context.
// Panics inside fn are recovered and logged so one task cannot crash teardown.
// Calls made after phase 2 has begun are ignored.
func (l *Lifecycle) Go(name string, fn func(context.Context)) {
	if fn == nil {
		return
	}
	l.mu.Lock()
	if l.phase >= phaseWaiting {
		l.mu.Unlock()
		slog.Warn("Skipping background task after shutdown wait began", "task", name)
		return
	}
	l.wg.Add(1)
	l.mu.Unlock()

	go func() {
		defer l.wg.Done()
		defer func() {
			if r := recover(); r != nil {
				slog.Error("Background task panicked", "task", name, "panic", r)
			}
		}()
		fn(l.ctx)
	}()
}

// OnStop registers a phase-1 hook executed in LIFO order before background
// tasks are cancelled and awaited.
func (l *Lifecycle) OnStop(name string, fn func(context.Context) error) {
	if fn == nil {
		return
	}
	l.mu.Lock()
	if l.phase >= phaseStopping {
		l.mu.Unlock()
		slog.Warn("OnStop hook registered after stop phase began; running immediately", "hook", name)
		_ = runHook(context.Background(), "stop", namedHook{name: name, fn: fn})
		return
	}
	l.stopHooks = append(l.stopHooks, namedHook{name: name, fn: fn})
	l.mu.Unlock()
}

// OnCleanup registers a phase-3 hook executed in LIFO order after all OnStop
// hooks and tracked Go tasks have finished.
func (l *Lifecycle) OnCleanup(name string, fn func(context.Context) error) {
	if fn == nil {
		return
	}
	l.mu.Lock()
	if l.phase >= phaseCleanup {
		l.mu.Unlock()
		slog.Warn("OnCleanup hook registered after cleanup phase began; running immediately", "hook", name)
		_ = runHook(context.Background(), "cleanup", namedHook{name: name, fn: fn})
		return
	}
	l.cleanupHooks = append(l.cleanupHooks, namedHook{name: name, fn: fn})
	l.mu.Unlock()
}

// Shutdown executes all three teardown phases at most once and returns any
// joined errors from hooks or waiting for background tasks.
func (l *Lifecycle) Shutdown(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	l.once.Do(func() {
		var errs []error

		// Phase 1: stop ingress and producers (LIFO).
		l.mu.Lock()
		l.phase = phaseStopping
		stops := l.stopHooks
		l.stopHooks = nil
		l.mu.Unlock()

		for _, h := range slices.Backward(stops) {
			if err := runHook(ctx, "stop", h); err != nil {
				errs = append(errs, err)
			}
		}

		// Phase 2: cancel task context and await tracked goroutines.
		l.mu.Lock()
		l.phase = phaseWaiting
		l.mu.Unlock()

		l.cancel()

		waitDone := make(chan struct{})
		go func() {
			l.wg.Wait()
			close(waitDone)
		}()
		select {
		case <-waitDone:
		case <-ctx.Done():
			slog.Warn("Timed out waiting for background tasks to finish", "error", ctx.Err())
			errs = append(errs, fmt.Errorf("wait background tasks: %w", ctx.Err()))
		}

		// Phase 3: release underlying resources (LIFO).
		l.mu.Lock()
		l.phase = phaseCleanup
		cleanups := l.cleanupHooks
		l.cleanupHooks = nil
		l.mu.Unlock()

		for _, h := range slices.Backward(cleanups) {
			if err := runHook(ctx, "cleanup", h); err != nil {
				errs = append(errs, err)
			}
		}

		l.mu.Lock()
		l.phase = phaseDone
		l.mu.Unlock()

		l.shutdownErr = errors.Join(errs...)
	})
	return l.shutdownErr
}

func runHook(ctx context.Context, phase string, h namedHook) (err error) {
	started := time.Now()
	defer func() {
		dur := time.Since(started).Round(time.Millisecond)
		if r := recover(); r != nil {
			slog.Error("Shutdown hook panicked", "phase", phase, "hook", h.name, "duration", dur, "panic", r)
			err = fmt.Errorf("%s %s: panic: %v", phase, h.name, r)
			return
		}
		if err != nil {
			slog.Error("Shutdown hook failed", "phase", phase, "hook", h.name, "duration", dur, "error", err)
			err = fmt.Errorf("%s %s: %w", phase, h.name, err)
			return
		}
		slog.Debug("Shutdown hook completed", "phase", phase, "hook", h.name, "duration", dur)
	}()
	return h.fn(ctx)
}
