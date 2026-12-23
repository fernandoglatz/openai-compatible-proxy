package scheduler

import (
	"testing"
	"time"
)

type clock struct{ t time.Time }

func (c *clock) now() time.Time          { return c.t }
func (c *clock) advance(d time.Duration) { c.t = c.t.Add(d) }

func TestSessionTrackerCountsTurnsAndKeepsLastRequest(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)}
	tracker := NewSessionTracker(30*time.Minute, c.now)

	tracker.Seen(Request{Key: "A", Model: "m1", Path: "/v1/chat/completions", Client: "opencode/1", Preview: "first"})
	tracker.Finished("A", OutcomeToolCall)
	c.advance(time.Minute)
	tracker.Seen(Request{Key: "A", Model: "m2", Path: "/v1/messages", Client: "opencode/1", Preview: "second"})
	tracker.Finished("A", OutcomeCompleted)

	sessions := tracker.List()
	if len(sessions) != 1 {
		t.Fatalf("List() = %+v, want one session", sessions)
	}
	got := sessions[0]
	if got.Turns != 2 || got.LastOutcome != OutcomeCompleted {
		t.Errorf("Turns=%d LastOutcome=%q, want 2 and completed", got.Turns, got.LastOutcome)
	}
	if got.Model != "m2" || got.Path != "/v1/messages" || got.Preview != "second" {
		t.Errorf("last request = %+v, want the second one", got)
	}
	if !got.FirstSeen.Equal(time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)) || !got.LastSeen.Equal(c.t) {
		t.Errorf("FirstSeen=%v LastSeen=%v", got.FirstSeen, got.LastSeen)
	}
}

// A request still queued or running has no outcome yet, but it is a turn in progress.
func TestSessionTrackerSeenWithoutFinishHasNoOutcome(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)}
	tracker := NewSessionTracker(30*time.Minute, c.now)

	tracker.Seen(Request{Key: "A"})
	if got := tracker.List()[0]; got.Turns != 1 || got.LastOutcome != "" {
		t.Errorf("got %+v, want 1 turn and no outcome", got)
	}
}

func TestSessionTrackerPrunesIdleSessions(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)}
	tracker := NewSessionTracker(30*time.Minute, c.now)

	tracker.Seen(Request{Key: "old"})
	c.advance(2 * time.Minute)
	tracker.Seen(Request{Key: "recent"})
	c.advance(29 * time.Minute) // old: 31 min idle, recent: 29 min idle

	sessions := tracker.List()
	if len(sessions) != 1 || sessions[0].Key != "recent" {
		t.Errorf("List() = %+v, want only recent", sessions)
	}
}

// Finishing refreshes LastSeen: a long generation must not be pruned the moment it ends.
func TestSessionTrackerFinishRefreshesLastSeen(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)}
	tracker := NewSessionTracker(30*time.Minute, c.now)

	tracker.Seen(Request{Key: "A"})
	c.advance(40 * time.Minute)
	tracker.Finished("A", OutcomeCompleted)

	if sessions := tracker.List(); len(sessions) != 1 {
		t.Errorf("List() = %+v, want A kept after finishing", sessions)
	}
}

func TestSessionTrackerOrdersByLastSeen(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)}
	tracker := NewSessionTracker(30*time.Minute, c.now)

	tracker.Seen(Request{Key: "A"})
	c.advance(time.Second)
	tracker.Seen(Request{Key: "B"})
	c.advance(time.Second)
	tracker.Seen(Request{Key: "A"})

	sessions := tracker.List()
	if sessions[0].Key != "A" || sessions[1].Key != "B" {
		t.Errorf("order = %s, %s; want A (most recent) first", sessions[0].Key, sessions[1].Key)
	}
}

func TestSessionTrackerFinishedForUnknownSessionIsIgnored(t *testing.T) {
	tracker := NewSessionTracker(30*time.Minute, time.Now)
	tracker.Finished("ghost", OutcomeError)
	if sessions := tracker.List(); len(sessions) != 0 {
		t.Errorf("List() = %+v, want empty", sessions)
	}
}
