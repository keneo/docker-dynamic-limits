package ollama

import (
	"log"
	"sync"

	"github.com/keneo/docker-dynamic-limits/internal/events"
	"github.com/keneo/docker-dynamic-limits/internal/model"
	"github.com/keneo/docker-dynamic-limits/internal/store"
)

// BidUsageKey is the usage key under which a container's shared inference
// bid is persisted.
const BidUsageKey model.LimitType = "inference-bid"

// legacyBidKeys are the per-provider usage keys used before the bid was
// shared. They are still written (with the same value) so that readers of
// the old keys keep working, and read once as a fallback on restore.
var legacyBidKeys = []model.LimitType{"ollama-bid", "lmstudio-bid"}

// BidBook holds one standing bid per container, shared by every inference
// queue attached to it (Ollama and LM Studio), plus the default bid used
// when a container has none. Setting a bid re-prioritises the container's
// pending entries in all attached queues.
type BidBook struct {
	mu         sync.Mutex
	bids       map[string]int64 // containerID → standing bid (milli-cents per wall-second)
	defaultBid int64
	store      store.DataStore
	queues     []*Queue
}

// NewBidBook creates a bid book persisting bids to st (may be nil).
func NewBidBook(st store.DataStore, defaultBid int64) *BidBook {
	return &BidBook{
		bids:       make(map[string]int64),
		defaultBid: defaultBid,
		store:      st,
	}
}

func (b *BidBook) attach(q *Queue) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.queues = append(b.queues, q)
}

// Set sets a container's standing bid for all inference providers, persists
// it and publishes the bid change event of every attached queue.
func (b *BidBook) Set(containerID string, bid int64) {
	b.mu.Lock()
	b.bids[containerID] = bid
	queues := append([]*Queue(nil), b.queues...)
	b.mu.Unlock()

	if b.store != nil {
		b.store.SetUsage(containerID, BidUsageKey, bid)
		for _, k := range legacyBidKeys {
			b.store.SetUsage(containerID, k, bid)
		}
	}
	for _, q := range queues {
		q.applyBid(containerID, bid)
		if q.bus != nil {
			q.bus.PublishData(q.cfg.Provider.BidChangeEvent, containerID, events.OllamaBidChangeData{Bid: bid})
		}
	}
}

// Get returns a container's standing bid (0 if it has none).
func (b *BidBook) Get(containerID string) int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.bids[containerID]
}

// Effective returns the bid a new request of the container is queued with:
// its standing bid, or the default bid when that is 0.
func (b *BidBook) Effective(containerID string) int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	if bid := b.bids[containerID]; bid != 0 {
		return bid
	}
	return b.defaultBid
}

// Default returns the default bid.
func (b *BidBook) Default() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.defaultBid
}

// SetDefault sets the default bid.
func (b *BidBook) SetDefault(bid int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.defaultBid = bid
}

// Remove forgets a container's bid (container removed).
func (b *BidBook) Remove(containerID string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.bids, containerID)
}

// Restore loads persisted bids for the given containers. A container without
// a shared bid gets the highest of its legacy per-provider bids.
func (b *BidBook) Restore(containerIDs []string) {
	if b.store == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, id := range containerIDs {
		bid, err := b.store.GetUsage(id, BidUsageKey)
		if err != nil {
			continue
		}
		if bid == 0 {
			for _, k := range legacyBidKeys {
				if v, err := b.store.GetUsage(id, k); err == nil && v > bid {
					bid = v
				}
			}
		}
		if bid > 0 {
			b.bids[id] = bid
			log.Printf("[bids] restored bid for %s: %d milli-cents/wall-sec", id, bid)
		}
	}
}
