package relay

import "sync"

// FeedNotifier broadcasts a signal whenever new data, status events, or config changes commit.
type FeedNotifier struct {
	mu sync.Mutex
	ch chan struct{}
}

// NewFeedNotifier constructs an initialized FeedNotifier.
func NewFeedNotifier() *FeedNotifier {
	return &FeedNotifier{ch: make(chan struct{})}
}

// WaitChan returns a channel that is closed on the next Notify call.
// Callers must obtain WaitChan before querying Postgres so concurrent Notify calls are never missed.
func (n *FeedNotifier) WaitChan() <-chan struct{} {
	n.mu.Lock()
	ch := n.ch
	n.mu.Unlock()
	return ch
}

// Notify wakes all current long-poll waiters and allocates a fresh channel for future waiters.
func (n *FeedNotifier) Notify() {
	n.mu.Lock()
	close(n.ch)
	n.ch = make(chan struct{})
	n.mu.Unlock()
}
