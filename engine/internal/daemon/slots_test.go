package daemon

import (
	"context"
	"testing"
	"time"
)

func acquireAsync(s *slots, ctx context.Context, count int) <-chan int {
	got := make(chan int, 1)
	go func() {
		taken, err := s.acquire(ctx, count)
		if err != nil {
			taken = -1
		}
		got <- taken
	}()
	return got
}

func waitQueued(t *testing.T, s *slots, want int) {
	t.Helper()
	for range 100 {
		if _, _, queued := s.state(); queued == want {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("queue never reached %d", want)
}

func TestSlotsCapAndOrder(t *testing.T) {
	s := newSlots(4)
	if taken, _ := s.acquire(context.Background(), 10); taken != 4 {
		t.Fatalf("capped claim took %d, want 4", taken)
	}
	first := acquireAsync(s, context.Background(), 3)
	waitQueued(t, s, 1)
	second := acquireAsync(s, context.Background(), 1)
	waitQueued(t, s, 2)

	// One free slot fits the second claim, but it waits behind the first.
	s.release(1)
	select {
	case <-second:
		t.Fatal("a later claim went before an earlier one")
	case <-time.After(20 * time.Millisecond):
	}
	s.release(3)
	if taken := <-first; taken != 3 {
		t.Fatalf("first took %d", taken)
	}
	if taken := <-second; taken != 1 {
		t.Fatalf("second took %d", taken)
	}
	if _, free, queued := s.state(); free != 0 || queued != 0 {
		t.Fatalf("free %d queued %d", free, queued)
	}
}

func TestSlotsGiveUp(t *testing.T) {
	s := newSlots(2)
	s.acquire(context.Background(), 2)
	ctx, cancel := context.WithCancel(context.Background())
	gaveUp := acquireAsync(s, ctx, 2)
	waitQueued(t, s, 1)
	behind := acquireAsync(s, context.Background(), 1)
	waitQueued(t, s, 2)
	cancel()
	if taken := <-gaveUp; taken != -1 {
		t.Fatalf("cancelled claim took %d", taken)
	}
	s.release(2)
	if taken := <-behind; taken != 1 {
		t.Fatalf("claim behind a cancelled one took %d", taken)
	}
	if _, free, queued := s.state(); free != 1 || queued != 0 {
		t.Fatalf("free %d queued %d", free, queued)
	}
}

func TestSlotsResize(t *testing.T) {
	s := newSlots(4)
	s.acquire(context.Background(), 4)
	waiting := acquireAsync(s, context.Background(), 3)
	waitQueued(t, s, 1)
	// Shrink below what runs hold: the waiting claim shrinks to the new total, and waits.
	s.resize(2)
	s.release(3)
	select {
	case <-waiting:
		t.Fatal("granted while the slots in use are still above the new total")
	case <-time.After(20 * time.Millisecond):
	}
	s.release(1)
	if taken := <-waiting; taken != 2 {
		t.Fatalf("took %d after the shrink, want 2", taken)
	}
	// Grow: a new claim fits at once.
	s.resize(5)
	if taken, err := s.acquire(context.Background(), 3); taken != 3 || err != nil {
		t.Fatalf("after growing: took %d, %v", taken, err)
	}
	if total, free, queued := s.state(); total != 5 || free != 0 || queued != 0 {
		t.Fatalf("total %d free %d queued %d", total, free, queued)
	}
}
