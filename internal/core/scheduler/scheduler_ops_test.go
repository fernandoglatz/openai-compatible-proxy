package scheduler

import (
	"context"
	"errors"
	"testing"
	"time"
)

// acquireAsync starts AcquireRequest in the background and reports its result.
type acquireResult struct {
	release func(bool)
	err     error
}

func acquireAsync(s *Scheduler, req Request) chan acquireResult {
	ch := make(chan acquireResult, 1)
	go func() {
		release, err := s.AcquireRequest(context.Background(), req)
		ch <- acquireResult{release, err}
	}()
	return ch
}

// waitQueued blocks until the scheduler's queue holds n entries.
func waitQueued(t *testing.T, s *Scheduler, n int) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if len(s.Snapshot().Queue) == n {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("queue never reached %d entries: %+v", n, s.Snapshot().Queue)
}

func receive(t *testing.T, ch chan acquireResult, msg string) acquireResult {
	t.Helper()
	select {
	case result := <-ch:
		return result
	case <-time.After(time.Second):
		t.Fatal(msg)
		return acquireResult{}
	}
}

func assertPending(t *testing.T, ch chan acquireResult, msg string) {
	t.Helper()
	select {
	case <-ch:
		t.Fatal(msg)
	case <-time.After(50 * time.Millisecond):
	}
}

func TestSnapshotShowsRunningAndQueue(t *testing.T) {
	s := NewScheduler(time.Second)
	release, err := s.AcquireRequest(context.Background(), Request{ID: "r1", Key: "A", Model: "m", Path: "/v1/chat/completions", Preview: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	defer release(true)

	acquireAsync(s, Request{ID: "r2", Key: "B"})
	waitQueued(t, s, 1) // arrivals are ordered only once each has queued
	acquireAsync(s, Request{ID: "r3", Key: "C"})
	waitQueued(t, s, 2)

	snapshot := s.Snapshot()
	if snapshot.Running == nil || snapshot.Running.ID != "r1" || snapshot.Running.Preview != "hello" {
		t.Errorf("Running = %+v, want r1 with its metadata", snapshot.Running)
	}
	if snapshot.Running.Since.IsZero() {
		t.Error("Running.Since is zero")
	}
	if snapshot.Queue[0].Key != "B" || snapshot.Queue[1].Key != "C" {
		t.Errorf("Queue = %+v, want B then C", snapshot.Queue)
	}
	if snapshot.Paused || snapshot.Hold != nil {
		t.Errorf("Paused=%v Hold=%+v, want neither", snapshot.Paused, snapshot.Hold)
	}
}

func TestCancelSessionDropsAllItsWaiters(t *testing.T) {
	s := NewScheduler(time.Second)
	release := mustAcquire(t, s, "A")

	b1 := acquireAsync(s, Request{ID: "b1", Key: "B"})
	waitQueued(t, s, 1)
	c1 := acquireAsync(s, Request{ID: "c1", Key: "C"})
	waitQueued(t, s, 2)
	b2 := acquireAsync(s, Request{ID: "b2", Key: "B"})
	waitQueued(t, s, 3)

	if !s.CancelSession("B") {
		t.Fatal("CancelSession(B) = false, want true")
	}
	for _, ch := range []chan acquireResult{b1, b2} {
		if result := receive(t, ch, "B waiter not released"); !errors.Is(result.err, ErrCancelled) {
			t.Errorf("B waiter err = %v, want ErrCancelled", result.err)
		}
	}
	if queue := s.Snapshot().Queue; len(queue) != 1 || queue[0].Key != "C" {
		t.Errorf("Queue = %+v, want only C", queue)
	}

	release(true)
	if result := receive(t, c1, "C not granted after A released"); result.err != nil {
		t.Errorf("C err = %v", result.err)
	} else {
		result.release(true)
	}
}

func TestCancelSessionCancelsRunningContext(t *testing.T) {
	s := NewScheduler(time.Second)
	cancelled := make(chan struct{})
	release, err := s.AcquireRequest(context.Background(), Request{ID: "r1", Key: "A", Cancel: func() { close(cancelled) }})
	if err != nil {
		t.Fatal(err)
	}
	defer release(true)

	if !s.CancelSession("A") {
		t.Fatal("CancelSession(A) = false, want true")
	}
	select {
	case <-cancelled:
	case <-time.After(time.Second):
		t.Fatal("running request's Cancel was not called")
	}
}

func TestPrioritizeSessionMovesWaitersToFrontInOrder(t *testing.T) {
	s := NewScheduler(time.Second)
	release := mustAcquire(t, s, "A")
	defer release(true)

	acquireAsync(s, Request{ID: "b1", Key: "B"})
	waitQueued(t, s, 1)
	acquireAsync(s, Request{ID: "c1", Key: "C"})
	waitQueued(t, s, 2)
	acquireAsync(s, Request{ID: "c2", Key: "C"})
	waitQueued(t, s, 3)

	if !s.PrioritizeSession("C") {
		t.Fatal("PrioritizeSession(C) = false, want true")
	}
	queue := s.Snapshot().Queue
	got := []string{queue[0].ID, queue[1].ID, queue[2].ID}
	want := []string{"c1", "c2", "b1"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("queue order = %v, want %v", got, want)
		}
	}
}

func TestEndHoldPromotesHeadImmediately(t *testing.T) {
	s := NewScheduler(time.Hour)
	release := mustAcquire(t, s, "A")
	b := acquireAsync(s, Request{ID: "b1", Key: "B"})
	waitQueued(t, s, 1)

	release(false) // tool call: A keeps the slot for the grace window
	assertPending(t, b, "B granted while A still holds the slot")
	hold := s.Snapshot().Hold
	if hold == nil || hold.Key != "A" || hold.Until.IsZero() {
		t.Fatalf("Hold = %+v, want A with an expiry", hold)
	}

	if !s.EndHold() {
		t.Fatal("EndHold() = false, want true")
	}
	if result := receive(t, b, "B not granted after EndHold"); result.err != nil {
		t.Errorf("B err = %v", result.err)
	} else {
		result.release(true)
	}
	if s.Snapshot().Hold != nil {
		t.Error("Hold still reported after EndHold")
	}
}

func TestPauseBlocksGrantsUntilResume(t *testing.T) {
	s := NewScheduler(10 * time.Millisecond)
	release := mustAcquire(t, s, "A")
	s.Pause()

	// The running request is untouched; neither its own session nor another starts.
	sameSession := acquireAsync(s, Request{ID: "a2", Key: "A"})
	other := acquireAsync(s, Request{ID: "b1", Key: "B"})
	waitQueued(t, s, 2)
	release(false)
	assertPending(t, sameSession, "same session granted while paused")
	assertPending(t, other, "other session granted while paused (idle timer)")

	// A new arrival on an idle scheduler does not take the fast path either.
	if !s.Snapshot().Paused {
		t.Fatal("Snapshot().Paused = false")
	}

	s.Resume()
	result := receive(t, sameSession, "active session not granted after Resume")
	assertPending(t, other, "two requests granted at once after Resume")
	result.release(true)
	if next := receive(t, other, "B not granted after A finished"); next.err == nil {
		next.release(true)
	}
}

func TestPauseHoldsFastPath(t *testing.T) {
	s := NewScheduler(time.Second)
	s.Pause()
	pending := acquireAsync(s, Request{ID: "a1", Key: "A"})
	assertPending(t, pending, "request granted on an idle but paused scheduler")
	s.Resume()
	if result := receive(t, pending, "not granted after Resume"); result.err == nil {
		result.release(true)
	}
}

func TestOperationsOnUnknownSessionReturnFalse(t *testing.T) {
	s := NewScheduler(time.Second)
	if s.CancelSession("nobody") || s.PrioritizeSession("nobody") || s.EndHold() {
		t.Error("operation on an idle scheduler reported success")
	}
}

// Regression: a hold expiring after its only waiter left kept the old session
// "active", so the next different session queued behind nobody, forever.
func TestHoldExpiryWithEmptyQueueClearsActive(t *testing.T) {
	s := NewScheduler(20 * time.Millisecond)
	release := mustAcquire(t, s, "A")

	ctx, cancel := context.WithCancel(context.Background())
	left := make(chan struct{})
	go func() {
		s.AcquireRequest(ctx, Request{ID: "b1", Key: "B"})
		close(left)
	}()
	waitQueued(t, s, 1)

	release(false) // A holds the slot for B's sake
	cancel()       // ...and B walks away
	<-left
	time.Sleep(60 * time.Millisecond) // the hold expires with nobody queued

	if result := receive(t, acquireAsync(s, Request{ID: "c1", Key: "C"}), "C blocked behind an expired hold"); result.err == nil {
		result.release(true)
	}
}

// Stop and Drop are separate dashboard buttons: each must leave the other half of
// the session alone.
func TestStopSessionLeavesWaitersAndDropSessionLeavesRunning(t *testing.T) {
	s := NewScheduler(time.Second)
	stopped := 0
	release, err := s.AcquireRequest(context.Background(), Request{ID: "a1", Key: "A", Cancel: func() { stopped++ }})
	if err != nil {
		t.Fatal(err)
	}
	defer release(true)
	other := acquireAsync(s, Request{ID: "b1", Key: "B"})
	waitQueued(t, s, 1)
	acquireAsync(s, Request{ID: "a2", Key: "A"})
	waitQueued(t, s, 2)

	if !s.DropSession("A") {
		t.Fatal("DropSession(A) = false, want true (a2 was waiting)")
	}
	if stopped != 0 {
		t.Error("DropSession cancelled the running request")
	}
	if queue := s.Snapshot().Queue; len(queue) != 1 || queue[0].ID != "b1" {
		t.Errorf("Queue = %+v, want only b1", queue)
	}

	if s.StopSession("B") {
		t.Error("StopSession(B) = true for a session that is only waiting")
	}
	assertPending(t, other, "B's waiter was released by StopSession")
	if !s.StopSession("A") || stopped != 1 {
		t.Errorf("StopSession(A): stopped=%d, want the running request cancelled once", stopped)
	}
	if s.DropSession("A") {
		t.Error("DropSession(A) = true with nothing of A waiting")
	}
}
