package ollama

import (
	"fmt"
	"net/http"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/keneo/docker-dynamic-limits/internal/events"
)

// Scheduler is the bid-priority queue that decides which inference request
// runs next. Several provider queues (Ollama, LM Studio) can share one
// scheduler when their servers compute on the same GPU: then only one request
// of all of them runs at a time, ordered by bid (FIFO for equal bids), and a
// container may have only one pending or active request across them.
//
// A Queue is the provider front end (paths, URL, models, HTTP client,
// events); it enqueues entries here and the scheduler hands each entry back
// to the queue it came from for processing.
type Scheduler struct {
	mu      sync.Mutex
	entries []*entry // sorted: highest bid first, FIFO for equal bids
	active  *entry   // currently being processed
	maxSize int

	sleepMu     sync.Mutex
	sleepEvents []sleepEvent

	wake     chan struct{} // buffered(1), signals the processor
	done     chan struct{}
	stopOnce sync.Once
}

// NewScheduler creates a scheduler holding at most maxSize pending entries
// (default 50) and starts its processor goroutine.
func NewScheduler(maxSize int) *Scheduler {
	if maxSize <= 0 {
		maxSize = 50
	}
	s := &Scheduler{
		maxSize: maxSize,
		wake:    make(chan struct{}, 1),
		done:    make(chan struct{}),
	}
	go s.processLoop()
	go s.sleepDetectorLoop()
	return s
}

// Stop shuts down the processor, fails pending entries and aborts the active one.
func (s *Scheduler) Stop() {
	s.stopOnce.Do(func() {
		close(s.done)
		s.cancelWhere(func(*entry) bool { return true }, "", "queue shutting down", true)
	})
}

// MaxSize returns the maximum number of pending entries.
func (s *Scheduler) MaxSize() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.maxSize
}

// SetMaxSize sets the maximum number of pending entries.
func (s *Scheduler) SetMaxSize(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.maxSize = n
}

// enqueue adds an entry unless its container already has a pending or active
// request (409) or the queue is full (503). It returns 0 on success.
func (s *Scheduler) enqueue(e *entry) (status int, msg string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active != nil && s.active.containerID == e.containerID {
		return http.StatusConflict, "container already has an active request"
	}
	for _, x := range s.entries {
		if x.containerID == e.containerID && atomic.LoadInt32(&x.cancelled) == 0 {
			return http.StatusConflict, "container already has a pending request"
		}
	}
	if len(s.entries) >= s.maxSize {
		return http.StatusServiceUnavailable, "queue is full"
	}
	s.entries = append(s.entries, e)
	s.sortEntries()
	select {
	case s.wake <- struct{}{}:
	default:
	}
	return 0, ""
}

func (s *Scheduler) processLoop() {
	for {
		select {
		case <-s.done:
			return
		case <-s.wake:
		}
		for {
			e := s.popNext()
			if e == nil {
				break
			}
			e.q.processEntry(e)
			s.mu.Lock()
			s.active = nil
			s.mu.Unlock()
		}
	}
}

// popNext takes the highest-bid live entry and makes it active.
func (s *Scheduler) popNext() *entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	for len(s.entries) > 0 {
		e := s.entries[0]
		s.entries = s.entries[1:]
		if atomic.LoadInt32(&e.cancelled) == 0 {
			e.started = true
			s.active = e
			return e
		}
	}
	return nil
}

// markTimedOut cancels an entry whose queue_timeout fired, unless it has
// already started (queue_timeout limits only the wait for a turn).
func (s *Scheduler) markTimedOut(e *entry) (started bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e.started {
		return true
	}
	atomic.StoreInt32(&e.cancelled, 1)
	return false
}

func (s *Scheduler) removeEntry(target *entry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, e := range s.entries {
		if e == target {
			s.entries = append(s.entries[:i], s.entries[i+1:]...)
			return
		}
	}
}

func (s *Scheduler) sortEntries() {
	sort.SliceStable(s.entries, func(i, j int) bool {
		return s.entries[i].bid > s.entries[j].bid
	})
}

// applyBid updates the bid of a container's pending entries and re-sorts.
func (s *Scheduler) applyBid(containerID string, bid int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range s.entries {
		if e.containerID == containerID && atomic.LoadInt32(&e.cancelled) == 0 {
			e.bid = bid
		}
	}
	s.sortEntries()
}

// cancelWhere cancels the pending entries matching match: each gets errMsg as
// its result and, when reason is set, its provider's cancel event. With
// active, a matching active request is aborted too (via its context, so it
// is not billed). It reports whether a pending entry was cancelled.
func (s *Scheduler) cancelWhere(match func(*entry) bool, reason, errMsg string, active bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	cancelled := false
	remaining := s.entries[:0]
	for _, e := range s.entries {
		if !match(e) {
			remaining = append(remaining, e)
			continue
		}
		if atomic.CompareAndSwapInt32(&e.cancelled, 0, 1) {
			cancelled = true
			e.cancel()
			e.resultCh <- &result{err: fmt.Errorf("%s", errMsg)}
			if reason != "" && e.q.bus != nil {
				e.q.bus.PublishData(e.q.cfg.Provider.CancelEvent, e.containerID, events.OllamaCancelData{Reason: reason})
			}
		}
	}
	s.entries = remaining
	if active && s.active != nil && match(s.active) {
		s.active.cancel()
	}
	return cancelled
}

// CancelEntry cancels a container's pending request, whichever provider it
// is for. The active request is not affected.
func (s *Scheduler) CancelEntry(containerID string) bool {
	return s.cancelWhere(func(e *entry) bool { return e.containerID == containerID }, "cancelled", "cancelled", false)
}

// Status returns the active request and the pending ones in turn order.
func (s *Scheduler) Status() QueueStatusResponse {
	s.mu.Lock()
	defer s.mu.Unlock()
	resp := QueueStatusResponse{Size: len(s.entries)}
	if s.active != nil {
		qe := s.active.status()
		resp.Active = &qe
	}
	for _, e := range s.entries {
		if atomic.LoadInt32(&e.cancelled) == 0 {
			resp.Pending = append(resp.Pending, e.status())
		}
	}
	return resp
}

func (e *entry) status() QueueEntry {
	return QueueEntry{
		ContainerID: e.containerID,
		Provider:    e.q.cfg.Provider.Name,
		Model:       e.model,
		Bid:         e.bid,
		EnqueuedAt:  e.enqueuedAt,
	}
}

func (s *Scheduler) sleepDetectorLoop() {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	last := time.Now().Round(0) // strip monotonic reading for wall-clock comparison
	for {
		select {
		case <-s.done:
			return
		case <-ticker.C:
			now := time.Now().Round(0) // strip monotonic reading
			elapsed := now.Sub(last)
			last = now
			if elapsed > 5*time.Second {
				s.recordSleep(now, elapsed-time.Second)
				// Reset the ticker — after VM suspend/resume the internal
				// monotonic-based timer can get stuck.
				ticker.Reset(time.Second)
			}
		}
	}
}

func (s *Scheduler) recordSleep(at time.Time, duration time.Duration) {
	s.sleepMu.Lock()
	defer s.sleepMu.Unlock()
	s.sleepEvents = append(s.sleepEvents, sleepEvent{at: at, duration: duration})
}

// sleepDuring returns the total sleep duration overlapping with the [start, end) range.
func (s *Scheduler) sleepDuring(start, end time.Time) time.Duration {
	s.sleepMu.Lock()
	defer s.sleepMu.Unlock()
	var total time.Duration
	for _, se := range s.sleepEvents {
		sleepStart := se.at.Add(-se.duration)
		sleepEnd := se.at
		overlapStart := sleepStart
		if start.After(overlapStart) {
			overlapStart = start
		}
		overlapEnd := sleepEnd
		if end.Before(overlapEnd) {
			overlapEnd = end
		}
		if overlapEnd.After(overlapStart) {
			total += overlapEnd.Sub(overlapStart)
		}
	}
	return total
}
