package controller

import (
	"context"
	"log/slog"
	"sync"

	"tide/internal/common"
	"tide/internal/pubsub"
	"tide/tide_server/auth"
	"tide/tide_server/db"

	"github.com/google/uuid"
)

// SyncHub centralizes all pubsub instances and connection tracking.
type SyncHub struct {
	dataBroker        *pubsub.Broker
	delayedDataBroker *pubsub.DelayedBroker
	missingDataBroker *pubsub.Broker
	statusBroker      *pubsub.Broker
	statusEventBroker *pubsub.Broker
	configBroker      *pubsub.Broker

	userManager      auth.UserManager
	permissionLoader auth.Permission

	subscribersMu     sync.Mutex
	subscribersByUser map[string]map[*pubsub.Subscriber]int
}

// NewSyncHub creates a SyncHub with the given pubsub instances and auth deps.
func NewSyncHub(
	dataBroker *pubsub.Broker,
	delayedDataBroker *pubsub.DelayedBroker,
	missingDataBroker *pubsub.Broker,
	statusBroker *pubsub.Broker,
	statusEventBroker *pubsub.Broker,
	configBroker *pubsub.Broker,
	userManager auth.UserManager,
	permissionLoader auth.Permission,
) *SyncHub {
	return &SyncHub{
		dataBroker:        dataBroker,
		delayedDataBroker: delayedDataBroker,
		missingDataBroker: missingDataBroker,
		statusBroker:      statusBroker,
		statusEventBroker: statusEventBroker,
		configBroker:      configBroker,
		userManager:       userManager,
		permissionLoader:  permissionLoader,
		subscribersByUser: make(map[string]map[*pubsub.Subscriber]int),
	}
}

func (h *SyncHub) TrackSubscriber(username string, subscriber *pubsub.Subscriber, connType int) {
	h.subscribersMu.Lock()
	defer h.subscribersMu.Unlock()
	if _, ok := h.subscribersByUser[username]; !ok {
		h.subscribersByUser[username] = make(map[*pubsub.Subscriber]int)
	}
	h.subscribersByUser[username][subscriber] = connType
}

func (h *SyncHub) UntrackSubscriber(username string, subscriber *pubsub.Subscriber) {
	h.subscribersMu.Lock()
	defer h.subscribersMu.Unlock()
	delete(h.subscribersByUser[username], subscriber)
	if len(h.subscribersByUser[username]) == 0 {
		delete(h.subscribersByUser, username)
	}
}

func (h *SyncHub) DisconnectUser(username string, connTypeMask int) {
	h.subscribersMu.Lock()
	defer h.subscribersMu.Unlock()
	for subscriber, connType := range h.subscribersByUser[username] {
		if connTypeMask&connType != 0 {
			subscriber.Cancel()
		}
	}
}

func (h *SyncHub) DisconnectAll(connTypeMask int) {
	h.subscribersMu.Lock()
	defer h.subscribersMu.Unlock()
	for _, userSubscribers := range h.subscribersByUser {
		for subscriber, connType := range userSubscribers {
			if connTypeMask&connType != 0 {
				subscriber.Cancel()
			}
		}
	}
}

func (h *SyncHub) UpdatePermissions(username string, userPermissions map[uuid.UUID][]string) {
	h.subscribersMu.Lock()
	defer h.subscribersMu.Unlock()

	var allowedTopics pubsub.TopicSet
	if userPermissions != nil {
		allowedTopics = uuidStringsMapToTopics(userPermissions)
	}
	var configSubscribers []*pubsub.Subscriber
	for subscriber, connType := range h.subscribersByUser[username] {
		if connTypeWebBrowser&connType != 0 {
			h.dataBroker.RestrictTopics(subscriber, allowedTopics)
		}
		if connTypeSyncData&connType != 0 {
			subscriber.Cancel()
		}
		if connTypeSyncConfig&connType != 0 {
			configSubscribers = append(configSubscribers, subscriber)
		}
	}
	if len(configSubscribers) > 0 {
		availableItems, err := db.GetAvailableItems()
		if err != nil {
			slog.Error("Failed to get available items for permission change", "username", username, "error", err)
			for _, subscriber := range configSubscribers {
				subscriber.Cancel()
			}
			return
		}
		filteredAvailableItems := make(common.UUIDStringsMap)
		for _, stationItem := range availableItems {
			if _, ok := allowedTopics[stationItem]; ok || allowedTopics == nil {
				filteredAvailableItems[stationItem.StationId] = append(filteredAvailableItems[stationItem.StationId], stationItem.ItemName)
			}
		}
		msg := SendMsgStruct{Type: kMsgUpdateAvailable, Body: filteredAvailableItems}
		for _, subscriber := range configSubscribers {
			select {
			case subscriber.Ch <- msg:
			default:
				subscriber.Cancel()
			}
		}
	}
}

func (h *SyncHub) BroadcastAvailableChange(availableItemsByStation map[uuid.UUID][]string) {
	h.subscribersMu.Lock()
	defer h.subscribersMu.Unlock()
	for username, userSubscribers := range h.subscribersByUser {
		var configSubscribers []*pubsub.Subscriber
		for subscriber, connType := range userSubscribers {
			if connTypeSyncConfig&connType != 0 {
				configSubscribers = append(configSubscribers, subscriber)
			}
		}
		if len(configSubscribers) == 0 {
			continue
		}
		user, err := h.userManager.GetUser(username)
		if err != nil {
			slog.Error("Failed to get user for available change", "error", err)
			for _, subscriber := range configSubscribers {
				subscriber.Cancel()
			}
			continue
		}
		var allowedTopics pubsub.TopicSet
		if user.Role < auth.Admin {
			userPermissions, err := h.permissionLoader.GetPermissions(username)
			if err != nil {
				slog.Error("Failed to get permissions for available change", "error", err)
				for _, subscriber := range configSubscribers {
					subscriber.Cancel()
				}
				continue
			}
			allowedTopics = uuidStringsMapToTopics(userPermissions)
		}
		filteredAvailableItems := make(common.UUIDStringsMap)
		for stationID, itemNames := range availableItemsByStation {
			for _, itemName := range itemNames {
				if _, ok := allowedTopics[common.StationItemStruct{StationId: stationID, ItemName: itemName}]; ok || allowedTopics == nil {
					filteredAvailableItems[stationID] = append(filteredAvailableItems[stationID], itemName)
				}
			}
		}
		msg := SendMsgStruct{Type: kMsgUpdateAvailable, Body: filteredAvailableItems}
		for _, subscriber := range configSubscribers {
			select {
			case subscriber.Ch <- msg:
			default:
				subscriber.Cancel()
			}
		}
	}
}

func (h *SyncHub) BroadcastAddItems() {
	availableItems, err := db.GetAvailableItems()
	if err != nil {
		slog.Error("Failed to get available items", "error", err)
		return
	}
	availableItemsByStation := make(map[uuid.UUID][]string)
	for _, stationItem := range availableItems {
		availableItemsByStation[stationItem.StationId] = append(availableItemsByStation[stationItem.StationId], stationItem.ItemName)
	}
	h.BroadcastAvailableChange(availableItemsByStation)
}

func (h *SyncHub) NewSubscriber(ctx context.Context, cancel context.CancelFunc, writeMessage func(any) error) *pubsub.Subscriber {
	subscriber := pubsub.NewSubscriber(1000, cancel)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case message, ok := <-subscriber.Ch:
				if !ok {
					return
				}
				if writeMessage(message) != nil {
					subscriber.Cancel()
					return
				}
			}
		}
	}()
	return subscriber
}

// BrokerKind identifies a broker managed by SyncHub.
type BrokerKind int

const (
	BrokerData BrokerKind = iota
	BrokerMissingData
	BrokerStatus
	BrokerStatusEvent
	BrokerConfig
)

func (h *SyncHub) brokerByKind(kind BrokerKind) *pubsub.Broker {
	switch kind {
	case BrokerData:
		return h.dataBroker
	case BrokerMissingData:
		return h.missingDataBroker
	case BrokerStatus:
		return h.statusBroker
	case BrokerStatusEvent:
		return h.statusEventBroker
	case BrokerConfig:
		return h.configBroker
	default:
		return nil
	}
}

func (h *SyncHub) Publish(kind BrokerKind, message any, topic any) {
	broker := h.brokerByKind(kind)
	if broker == nil {
		return
	}
	broker.Publish(message, topic)
}

func (h *SyncHub) PublishDelayedData(message any, topic any) {
	h.delayedDataBroker.Publish(message, topic)
}

func (h *SyncHub) Subscribe(kind BrokerKind, subscriber *pubsub.Subscriber, topics pubsub.TopicSet) {
	broker := h.brokerByKind(kind)
	if broker == nil {
		return
	}
	broker.Subscribe(subscriber, topics)
}

func (h *SyncHub) Unsubscribe(kind BrokerKind, subscriber *pubsub.Subscriber) {
	broker := h.brokerByKind(kind)
	if broker == nil {
		return
	}
	broker.Unsubscribe(subscriber)
}
