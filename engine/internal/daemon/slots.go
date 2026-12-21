// Worker slots shared by every run of the daemon, handed out first come, first served.

package daemon

import (
	"context"
	"sync"
)

type slots struct {
	mu    sync.Mutex
	total int
	free  int
	queue []*slotWaiter
}

type slotWaiter struct {
	count int
	ready chan struct{}
}

func newSlots(total int) *slots {
	return &slots{total: total, free: total}
}

// Takes count slots (capped at the total), waiting behind earlier claims. Returns the count
// taken, or an error when ctx ends first.
func (s *slots) acquire(ctx context.Context, count int) (int, error) {
	s.mu.Lock()
	count = min(max(count, 1), s.total)
	if len(s.queue) == 0 && s.free >= count {
		s.free -= count
		s.mu.Unlock()
		return count, nil
	}
	waiter := &slotWaiter{count: count, ready: make(chan struct{})}
	s.queue = append(s.queue, waiter)
	s.mu.Unlock()
	select {
	case <-waiter.ready:
		return waiter.count, nil
	case <-ctx.Done():
		s.mu.Lock()
		defer s.mu.Unlock()
		select {
		case <-waiter.ready:
			// Granted while giving up: hand the slots on.
			s.free += waiter.count
			s.grant()
		default:
			for i, queued := range s.queue {
				if queued == waiter {
					s.queue = append(s.queue[:i], s.queue[i+1:]...)
					break
				}
			}
			s.grant()
		}
		return 0, ctx.Err()
	}
}

// Changes the total. Runs keep the slots they hold: below the new total, free stays negative
// until enough of them end. A waiting claim above the new total shrinks to it.
func (s *slots) resize(total int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.free += total - s.total
	s.total = total
	for _, waiter := range s.queue {
		waiter.count = min(waiter.count, total)
	}
	s.grant()
}

func (s *slots) release(count int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.free += count
	s.grant()
}

// Wakes the waiters at the head of the queue that fit in the free slots. Called with s.mu held.
func (s *slots) grant() {
	for len(s.queue) > 0 && s.free >= s.queue[0].count {
		waiter := s.queue[0]
		s.queue = s.queue[1:]
		s.free -= waiter.count
		close(waiter.ready)
	}
}

func (s *slots) state() (total, free, queued int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.total, s.free, len(s.queue)
}
