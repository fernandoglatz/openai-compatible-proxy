package scheduler

import (
	"context"
	"errors"
	"sync"
	"time"
)

// ErrCancelled is returned by Acquire for a waiting request dropped from the dashboard.
var ErrCancelled = errors.New("request cancelled from the dashboard")

// ErrStopped is the cancellation cause of a running request stopped from the
// dashboard, so the code that sees the aborted stream can tell the client why.
var ErrStopped = errors.New("generation stopped from the dashboard")

// Request describes one gated request: the session it belongs to (Key) and what the
// dashboard shows about it. Cancel, when set, aborts the request's context; it is how
// a running generation is stopped.
type Request struct {
	ID      string
	Key     string
	Model   string
	Path    string
	Client  string
	Preview string
	Cancel  context.CancelFunc
}

// Entry is a request together with the moment it entered its current state
// (queued, or running).
type Entry struct {
	Request
	Since time.Time
}

// Hold reports a session keeping the idle slot for its grace window.
type Hold struct {
	Key   string
	Until time.Time
}

// Snapshot is a consistent view of the scheduler for the dashboard.
type Snapshot struct {
	Paused  bool
	Running *Entry
	Hold    *Hold
	Queue   []Entry
}

// Scheduler serializes generation requests so the backend keeps one conversation's
// context warm at a time. Capacity is one in-flight request. The session that most
// recently held the slot ("active") keeps priority: its next request jumps ahead of
// waiting sessions. A different session takes over only when the active session's
// last turn is done, or after an idle grace window elapses. While paused, nothing is
// granted; requests queue until Resume.
type Scheduler struct {
	idleTimeout time.Duration
	now         func() time.Time

	mu        sync.Mutex
	active    string    // session key currently entitled to the slot ("" = none)
	busy      bool      // a request is currently in flight
	paused    bool      // operator paused: no grants until Resume
	running   *Entry    // the in-flight request, when busy
	queue     []*waiter // FIFO of waiting requests
	timer     *time.Timer
	timerGen  uint64    // invalidates stale idle-timer callbacks
	holdUntil time.Time // when the armed idle timer fires
}

type waiter struct {
	entry Entry
	ready chan struct{} // closed when the slot is granted, or the waiter is cancelled
	err   error         // set before ready is closed when the waiter is cancelled
}

func NewScheduler(idleTimeout time.Duration) *Scheduler {
	return &Scheduler{idleTimeout: idleTimeout, now: time.Now}
}

// Acquire is AcquireRequest for a request known only by its session key.
func (s *Scheduler) Acquire(ctx context.Context, key string) (func(done bool), error) {
	return s.AcquireRequest(ctx, Request{Key: key})
}

// AcquireRequest blocks until this request may run, then returns a release function
// that MUST be called exactly once when the request finishes. done reports whether
// the session's turn is complete (true -> a waiting session may take over
// immediately; false -> hold the slot for the grace window so the active session can
// reclaim it). If ctx is canceled while waiting, it returns (nil, ctx.Err()); if the
// request is dropped from the dashboard, (nil, ErrCancelled).
func (s *Scheduler) AcquireRequest(ctx context.Context, req Request) (func(done bool), error) {
	s.mu.Lock()
	if !s.paused && !s.busy && (s.active == "" || s.active == req.Key) {
		s.grantLocked(Entry{Request: req, Since: s.now()})
		s.mu.Unlock()
		return s.releaseOnce(), nil
	}

	w := &waiter{entry: Entry{Request: req, Since: s.now()}, ready: make(chan struct{})}
	s.queue = append(s.queue, w)
	s.mu.Unlock()

	select {
	case <-w.ready:
		if w.err != nil {
			return nil, w.err
		}
		return s.releaseOnce(), nil
	case <-ctx.Done():
		s.mu.Lock()
		select {
		case <-w.ready:
			s.mu.Unlock()
			if w.err == nil {
				// Granted concurrently with cancellation: release so the slot is not
				// leaked, treating the vanished session as done for a prompt handoff.
				s.releaseOnce()(true)
			}
		default:
			s.removeWaiterLocked(w)
			s.mu.Unlock()
		}
		return nil, ctx.Err()
	}
}

func (s *Scheduler) releaseOnce() func(bool) {
	var once sync.Once
	return func(done bool) {
		once.Do(func() { s.release(done) })
	}
}

func (s *Scheduler) grantLocked(entry Entry) {
	s.active = entry.Key
	s.busy = true
	s.running = &entry
	s.cancelTimerLocked()
}

func (s *Scheduler) grantWaiterLocked(w *waiter) {
	w.entry.Since = s.now()
	s.grantLocked(w.entry)
	close(w.ready)
}

func (s *Scheduler) release(done bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.busy = false
	s.running = nil
	s.dispatchLocked(done)
}

// dispatchLocked hands the idle slot to the next request, if any may run now.
func (s *Scheduler) dispatchLocked(done bool) {
	if s.paused || s.busy {
		return
	}
	// 1. Same-session request already waiting -> keep it warm, grant immediately.
	if w := s.popWaiterLocked(s.active); w != nil {
		s.grantWaiterLocked(w)
		return
	}
	// 2. Nothing else waiting -> release ownership; next arrival starts fresh.
	if len(s.queue) == 0 {
		s.active = ""
		return
	}
	// 3. Other sessions waiting and the active session is done -> switch now.
	if done {
		s.promoteHeadLocked()
		return
	}
	// 4. Not done -> hold the slot for the grace window; if the active session
	// does not reclaim it, the timer promotes the head of the queue.
	s.armIdleTimerLocked()
}

func (s *Scheduler) popWaiterLocked(key string) *waiter {
	if key == "" {
		return nil
	}
	for i, w := range s.queue {
		if w.entry.Key == key {
			s.queue = append(s.queue[:i], s.queue[i+1:]...)
			return w
		}
	}
	return nil
}

func (s *Scheduler) removeWaiterLocked(target *waiter) {
	for i, w := range s.queue {
		if w == target {
			s.queue = append(s.queue[:i], s.queue[i+1:]...)
			return
		}
	}
}

func (s *Scheduler) promoteHeadLocked() {
	w := s.queue[0]
	s.queue = s.queue[1:]
	s.grantWaiterLocked(w)
}

func (s *Scheduler) cancelTimerLocked() {
	s.timerGen++
	s.holdUntil = time.Time{}
	if s.timer != nil {
		s.timer.Stop()
		s.timer = nil
	}
}

func (s *Scheduler) armIdleTimerLocked() {
	s.timerGen++
	gen := s.timerGen
	s.holdUntil = s.now().Add(s.idleTimeout)
	s.timer = time.AfterFunc(s.idleTimeout, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if gen != s.timerGen {
			return // superseded by a newer arm/cancel
		}
		s.timer = nil
		s.holdUntil = time.Time{}
		if s.paused || s.busy {
			return // Resume dispatches; a running request releases on its own
		}
		if len(s.queue) > 0 {
			s.promoteHeadLocked()
			return
		}
		// Every waiter left during the hold: nobody is owed the slot any more.
		s.active = ""
	})
}

// CancelSession drops every waiting request of the session and stops its running
// one, reporting whether it found either.
func (s *Scheduler) CancelSession(key string) bool {
	dropped := s.DropSession(key)
	stopped := s.StopSession(key)
	return dropped || stopped
}

// DropSession removes every waiting request of the session (their Acquire returns
// ErrCancelled) and reports whether it had any. Its running request is untouched.
func (s *Scheduler) DropSession(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	found := false
	kept := s.queue[:0]
	for _, w := range s.queue {
		if w.entry.Key == key {
			w.err = ErrCancelled
			close(w.ready)
			found = true
			continue
		}
		kept = append(kept, w)
	}
	s.queue = kept
	return found
}

// StopSession cancels the session's running request, reporting whether it was the
// one running. Its waiting requests are untouched.
func (s *Scheduler) StopSession(key string) bool {
	s.mu.Lock()
	var cancel context.CancelFunc
	running := s.running != nil && s.running.Key == key
	if running {
		cancel = s.running.Cancel
	}
	s.mu.Unlock()

	// Outside the lock: the cancel function belongs to the request's owner.
	if cancel != nil {
		cancel()
	}
	return running
}

// PrioritizeSession moves the session's waiting requests to the head of the queue,
// keeping their order, and reports whether it had any.
func (s *Scheduler) PrioritizeSession(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	front := make([]*waiter, 0, len(s.queue))
	rest := make([]*waiter, 0, len(s.queue))
	for _, w := range s.queue {
		if w.entry.Key == key {
			front = append(front, w)
		} else {
			rest = append(rest, w)
		}
	}
	if len(front) == 0 {
		return false
	}
	s.queue = append(front, rest...)
	return true
}

// EndHold ends a grace hold early, letting the next session in, and reports whether
// a hold was in effect.
func (s *Scheduler) EndHold() bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.busy || s.timer == nil {
		return false
	}
	s.cancelTimerLocked()
	s.dispatchLocked(true)
	return true
}

// Pause stops granting the slot; the running request, if any, finishes normally.
func (s *Scheduler) Pause() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.paused = true
}

// Resume lifts a pause and dispatches the queue.
func (s *Scheduler) Resume() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.paused {
		return
	}
	s.paused = false
	s.dispatchLocked(true)
}

// Snapshot returns a consistent copy of the scheduler's state.
func (s *Scheduler) Snapshot() Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()

	snapshot := Snapshot{Paused: s.paused, Queue: make([]Entry, 0, len(s.queue))}
	if s.running != nil {
		running := *s.running
		snapshot.Running = &running
	}
	if !s.busy && s.timer != nil {
		snapshot.Hold = &Hold{Key: s.active, Until: s.holdUntil}
	}
	for _, w := range s.queue {
		snapshot.Queue = append(snapshot.Queue, w.entry)
	}
	return snapshot
}
