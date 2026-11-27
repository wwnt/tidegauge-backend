package controller

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"tide/internal/syncwire"
	"tide/tide_client/db"
	"tide/tide_client/device"
	"tide/tide_client/global"

	"github.com/google/uuid"
	"github.com/hashicorp/yamux"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestServeClientConn_UploadAckLiveWakeAndSnapshot(t *testing.T) {
	require.NoError(t, db.ResetFixtures())

	oldSnapshotFn := onvifSnapshot
	onvifSnapshot = func(_, _, _ string) ([]byte, error) { return []byte("jpg1"), nil }
	t.Cleanup(func() { onvifSnapshot = oldSnapshotFn })

	tmp := global.Config.Cameras.List["camera1"]
	tmp.Snapshot = "http://example.invalid/snapshot"
	global.Config.Cameras.List["camera1"] = tmp

	cConn, sConn := net.Pipe()
	t.Cleanup(func() { _ = cConn.Close(); _ = sConn.Close() })

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	notify := make(chan struct{}, 1)
	clientErrCh := make(chan error, 1)
	go func() {
		clientErrCh <- serveClientConn(ctx, cConn, station1Info, []string{"gpio1"}, notify)
	}()

	sSess, err := yamux.Server(sConn, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = sSess.Close() })

	stream, err := sSess.Accept()
	require.NoError(t, err)
	t.Cleanup(func() { _ = stream.Close() })

	// 1. Handshake: FrameHello -> FrameHelloAck
	kind, payload, err := syncwire.ReadFrame(stream, 0)
	require.NoError(t, err)
	require.Equal(t, syncwire.FrameHello, kind)
	var hello syncwire.Hello
	require.NoError(t, syncwire.DecodeJSON(payload, &hello))
	require.Equal(t, station1Info.Identifier, hello.Identifier)
	require.Equal(t, []string{"gpio1"}, hello.GPIOItems)

	serverLogID := uuid.NewString()
	require.NoError(t, syncwire.WriteJSONFrame(stream, syncwire.FrameHelloAck, syncwire.HelloAck{
		ServerLogID:    serverLogID,
		AckedDataSeq:   0,
		AckedStatusSeq: 0,
	}))

	// 2. Receive initial backlog batch and send FramePushAck.
	kind, payload, err = syncwire.ReadFrame(stream, 0)
	require.NoError(t, err)
	require.Equal(t, syncwire.FramePushBatch, kind)
	batch, err := syncwire.DecodeBatch(payload)
	require.NoError(t, err)
	assert.Equal(t, db.SeedColumns, batch.Columns)
	assert.Len(t, batch.StatusEvents, 3)

	require.NoError(t, syncwire.WriteFrame(stream, syncwire.FramePushAck, syncwire.EncodePushAck(batch.DataMaxSeq, batch.StatusMaxSeq)))

	// Verify SaveAck persisted cleanly after receiving FramePushAck.
	require.Eventually(t, func() bool {
		st, gErr := db.GetSyncState()
		return gErr == nil && st.AckedDataSeq == batch.DataMaxSeq && st.AckedStatusSeq == batch.StatusMaxSeq && st.ServerLogID == serverLogID
	}, 2*time.Second, 10*time.Millisecond)

	// 3. Test reverse ONVIF snapshot stream concurrently while main stream waits on notify.
	cmdStream, err := sSess.Open()
	require.NoError(t, err)
	require.NoError(t, syncwire.WriteJSONFrame(cmdStream, syncwire.FrameCameraReq, syncwire.CameraReq{CameraName: "camera1"}))
	kind, payload, err = syncwire.ReadFrame(cmdStream, 0)
	require.NoError(t, err)
	require.Equal(t, syncwire.FrameCameraResp, kind)
	img, errMsg, err := syncwire.DecodeCameraResp(payload)
	require.NoError(t, err)
	assert.Empty(t, errMsg)
	assert.Equal(t, []byte("jpg1"), img)
	_ = cmdStream.Close()

	// 4. Push live sample into DataReceive/RecordRound -> wake notify -> verify new batch arrives.
	v := 4.5
	changed, err := db.RecordRound([]db.Sample{{ItemName: "item1", RecordedAt: 5000, Value: &v}})
	require.NoError(t, err)
	require.True(t, changed)
	signalNotify(notify)

	kind, payload, err = syncwire.ReadFrame(stream, 0)
	require.NoError(t, err)
	require.Equal(t, syncwire.FramePushBatch, kind)
	liveBatch, err := syncwire.DecodeBatch(payload)
	require.NoError(t, err)
	assert.Equal(t, []syncwire.DataColumn{{ItemName: "item1", Timestamps: []int64{5000}, Values: []float64{4.5}}}, liveBatch.Columns)
	require.NoError(t, syncwire.WriteFrame(stream, syncwire.FramePushAck, syncwire.EncodePushAck(liveBatch.DataMaxSeq, liveBatch.StatusMaxSeq)))

	cancel()
	select {
	case <-clientErrCh:
	case <-time.After(3 * time.Second):
		t.Fatal("client session did not exit on cancel")
	}
	_ = device.GPIOItems()
}

func TestSyncOnce_HTTPUpgradeNoClientTimeout(t *testing.T) {
	httpClient, cleanup := newStationHTTPClient()
	defer cleanup()
	assert.Zero(t, httpClient.Timeout)
	tr, ok := httpClient.Transport.(*http.Transport)
	require.True(t, ok)
	assert.False(t, tr.ForceAttemptHTTP2)
	assert.NotNil(t, tr.TLSNextProto)
	assert.Empty(t, tr.TLSNextProto)

	require.NoError(t, db.ResetFixtures())

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	handlerDone := make(chan error, 1)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != syncwire.StationPath {
			w.WriteHeader(http.StatusNotFound)
			handlerDone <- fmt.Errorf("unexpected path %q", r.URL.Path)
			return
		}
		if got := r.Header.Get("X-Station-Identifier"); got != station1Info.Identifier {
			w.WriteHeader(http.StatusUnauthorized)
			handlerDone <- fmt.Errorf("unexpected X-Station-Identifier %q", got)
			return
		}
		if got := r.Header.Get("Authorization"); got != "Bearer test-station-token" {
			w.WriteHeader(http.StatusUnauthorized)
			handlerDone <- fmt.Errorf("unexpected Authorization %q", got)
			return
		}
		conn, err := syncwire.HijackUpgrade(w)
		if err != nil {
			handlerDone <- err
			return
		}
		defer func() { _ = conn.Close() }()

		sess, err := yamux.Server(conn, nil)
		if err != nil {
			handlerDone <- err
			return
		}
		defer func() { _ = sess.Close() }()

		stream, err := sess.Accept()
		if err != nil {
			handlerDone <- err
			return
		}
		defer func() { _ = stream.Close() }()

		kind, payload, err := syncwire.ReadFrame(stream, syncwire.DefaultMaxFrameBytes)
		if err != nil {
			handlerDone <- err
			return
		}
		if kind != syncwire.FrameHello {
			handlerDone <- fmt.Errorf("expected FrameHello, got %d", kind)
			return
		}
		var hello syncwire.Hello
		if err := syncwire.DecodeJSON(payload, &hello); err != nil {
			handlerDone <- err
			return
		}
		if err := syncwire.WriteJSONFrame(stream, syncwire.FrameHelloAck, syncwire.HelloAck{
			ServerLogID:    uuid.NewString(),
			AckedDataSeq:   0,
			AckedStatusSeq: 0,
		}); err != nil {
			handlerDone <- err
			return
		}

		kind, payload, err = syncwire.ReadFrame(stream, syncwire.DefaultMaxFrameBytes)
		if err != nil {
			handlerDone <- err
			return
		}
		if kind != syncwire.FramePushBatch {
			handlerDone <- fmt.Errorf("expected FramePushBatch, got %d", kind)
			return
		}
		batch, err := syncwire.DecodeBatch(payload)
		if err != nil {
			handlerDone <- err
			return
		}
		if err := syncwire.WriteFrame(stream, syncwire.FramePushAck, syncwire.EncodePushAck(batch.DataMaxSeq, batch.StatusMaxSeq)); err != nil {
			handlerDone <- err
			return
		}

		// Keep the upgraded session open until the client tears it down on cancel.
		_, _, _ = syncwire.ReadFrame(stream, syncwire.DefaultMaxFrameBytes)
		handlerDone <- nil
	}))
	defer ts.Close()

	notify := make(chan struct{}, 1)
	clientErrCh := make(chan error, 1)
	go func() {
		clientErrCh <- syncOnce(ctx, ts.URL, "test-station-token", station1Info, []string{"gpio1"}, notify)
	}()

	require.Eventually(t, func() bool {
		st, gErr := db.GetSyncState()
		return gErr == nil && st.AckedDataSeq > 0 && st.AckedStatusSeq > 0
	}, 3*time.Second, 10*time.Millisecond)

	cancel()
	select {
	case err := <-clientErrCh:
		if err != nil && !errors.Is(err, context.Canceled) {
			require.EqualError(t, err, "sync session closed")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("syncOnce did not exit on context cancel")
	}
	select {
	case err := <-handlerDone:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("server handler did not finish")
	}
}
