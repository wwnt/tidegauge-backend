package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	"tide/internal/pubsub"
)

func TestSyncHub_NewSubscriber_NilMessageDoesNotStopWriterLoop(t *testing.T) {
	h := &SyncHub{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	called := make(chan struct{}, 2)
	subscriber := h.NewSubscriber(ctx, cancel, func(any) error {
		called <- struct{}{}
		return nil
	})

	subscriber.Ch <- nil
	subscriber.Ch <- "should-be-written"

	for range 2 {
		select {
		case <-called:
		case <-time.After(time.Second):
			t.Fatal("expected nil not to stop writer loop")
		}
	}
}

func TestSyncHub_NewSubscriber_WriteFailureCancelsContext(t *testing.T) {
	h := &SyncHub{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	subscriber := h.NewSubscriber(ctx, cancel, func(any) error {
		return errors.New("write failed")
	})
	subscriber.Ch <- "message"

	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("expected write failure to cancel subscriber context")
	}
}

func TestSyncHub_BrokerOverflowCancelsTrackedSubscriber(t *testing.T) {
	dataBroker := pubsub.NewBroker()
	h := NewSyncHub(
		dataBroker,
		pubsub.NewDelayedBroker(dataBroker, 0),
		pubsub.NewBroker(),
		pubsub.NewBroker(),
		pubsub.NewBroker(),
		pubsub.NewBroker(),
		nil,
		nil,
	)

	ctx, cancel := context.WithCancel(context.Background())
	subscriber := pubsub.NewSubscriber(1, cancel)
	subscriber.Ch <- "occupied"

	h.TrackSubscriber("u1", subscriber, connTypeSyncData)
	h.Subscribe(BrokerData, subscriber, nil)

	h.Publish(BrokerData, "new-message", nil)

	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("expected dropped subscriber to cancel tracked subscriber")
	}
}

func TestSyncHub_UpdatePermissions_ConfigChannelFullCancelsSubscriber(t *testing.T) {
	truncateDB(t)

	dataBroker := pubsub.NewBroker()
	h := NewSyncHub(
		dataBroker,
		pubsub.NewDelayedBroker(dataBroker, 0),
		pubsub.NewBroker(),
		pubsub.NewBroker(),
		pubsub.NewBroker(),
		pubsub.NewBroker(),
		nil,
		nil,
	)

	ctx, cancel := context.WithCancel(context.Background())
	subscriber := pubsub.NewSubscriber(1, cancel)
	subscriber.Ch <- "occupied"

	h.TrackSubscriber("u1", subscriber, connTypeSyncConfig)
	h.UpdatePermissions("u1", nil)

	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("expected full config channel to cancel subscriber")
	}
}
