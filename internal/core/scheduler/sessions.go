package scheduler

import (
	"sort"
	"sync"
	"time"
)

// Outcome is how a session's turn ended, as shown on the dashboard.
type Outcome string

const (
	OutcomeCompleted  Outcome = "completed"
	OutcomeToolCall   Outcome = "tool call"
	OutcomeError      Outcome = "error"
	OutcomeCancelled  Outcome = "cancelled"
	OutcomeClientLeft Outcome = "client left"
)

// SessionInfo is what the tracker remembers about one session: its latest request
// and how its turns went.
type SessionInfo struct {
	Key         string
	Client      string
	Model       string
	Path        string
	Preview     string
	FirstSeen   time.Time
	LastSeen    time.Time
	Turns       int
	LastOutcome Outcome
}

// SessionTracker keeps recent per-session statistics for the dashboard, in memory.
// Sessions idle for longer than the retention are forgotten.
type SessionTracker struct {
	retention time.Duration
	now       func() time.Time

	mu       sync.Mutex
	sessions map[string]*SessionInfo
}

func NewSessionTracker(retention time.Duration, now func() time.Time) *SessionTracker {
	return &SessionTracker{retention: retention, now: now, sessions: map[string]*SessionInfo{}}
}

// Seen records a new turn of req's session, replacing its latest-request details.
func (tracker *SessionTracker) Seen(req Request) {
	tracker.mu.Lock()
	defer tracker.mu.Unlock()

	now := tracker.now()
	info, ok := tracker.sessions[req.Key]
	if !ok {
		info = &SessionInfo{Key: req.Key, FirstSeen: now}
		tracker.sessions[req.Key] = info
	}
	info.Client, info.Model, info.Path, info.Preview = req.Client, req.Model, req.Path, req.Preview
	info.LastSeen = now
	info.Turns++
	info.LastOutcome = ""
}

// Finished records how the session's current turn ended.
func (tracker *SessionTracker) Finished(key string, outcome Outcome) {
	tracker.mu.Lock()
	defer tracker.mu.Unlock()

	if info, ok := tracker.sessions[key]; ok {
		info.LastOutcome = outcome
		info.LastSeen = tracker.now()
	}
}

// List returns the retained sessions, most recently seen first, after forgetting the
// ones idle past the retention.
func (tracker *SessionTracker) List() []SessionInfo {
	tracker.mu.Lock()
	defer tracker.mu.Unlock()

	cutoff := tracker.now().Add(-tracker.retention)
	sessions := make([]SessionInfo, 0, len(tracker.sessions))
	for key, info := range tracker.sessions {
		if info.LastSeen.Before(cutoff) {
			delete(tracker.sessions, key)
			continue
		}
		sessions = append(sessions, *info)
	}

	sort.Slice(sessions, func(i, j int) bool {
		return sessions[i].LastSeen.After(sessions[j].LastSeen)
	})
	return sessions
}
