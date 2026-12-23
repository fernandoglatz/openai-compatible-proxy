package controller

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"fernandoglatz/openai-compatible-proxy/internal/core/common/utils/exceptions"
	"fernandoglatz/openai-compatible-proxy/internal/core/entity"
	"fernandoglatz/openai-compatible-proxy/internal/core/scheduler"

	"github.com/gin-gonic/gin"
)

// lmStudioUIStub records the dashboard's calls to LM Studio.
type lmStudioUIStub struct {
	fetchErr   *exceptions.WrappedError
	fetchCalls int

	status      int
	body        string
	upstreamErr error
	gotPath     string
	gotBody     string

	wakeErr   error
	wakeCalls int

	hang bool // FetchAndSaveModels blocks until its context ends
}

func (stub *lmStudioUIStub) FetchAndSaveModels(ctx context.Context) *exceptions.WrappedError {
	stub.fetchCalls++
	if stub.hang {
		<-ctx.Done()
		return &exceptions.WrappedError{Message: ctx.Err().Error()}
	}
	return stub.fetchErr
}

func (stub *lmStudioUIStub) ProxyRequestStreaming(ctx context.Context, ginCtx *gin.Context, method string, path string, requestBody []byte, headers http.Header) error {
	return nil
}

func (stub *lmStudioUIStub) DoUpstreamRequest(ctx context.Context, method string, path string, body []byte) (*http.Response, error) {
	return nil, errors.New("the dashboard must not use the waking call")
}

func (stub *lmStudioUIStub) DoUpstreamRequestNoWake(ctx context.Context, method string, path string, body []byte) (*http.Response, error) {
	stub.gotPath, stub.gotBody = path, string(body)
	if stub.upstreamErr != nil {
		return nil, stub.upstreamErr
	}
	return &http.Response{StatusCode: stub.status, Body: io.NopCloser(strings.NewReader(stub.body))}, nil
}

func (stub *lmStudioUIStub) WakeHost(ctx context.Context) error {
	stub.wakeCalls++
	return stub.wakeErr
}

type uiFixture struct {
	engine   *gin.Engine
	sched    *scheduler.Scheduler
	tracker  *scheduler.SessionTracker
	lmStudio *lmStudioUIStub
	clock    *fakeClock
}

func newUIFixture(t *testing.T) *uiFixture {
	t.Helper()
	gin.SetMode(gin.TestMode)
	fixture := &uiFixture{
		sched:    scheduler.NewScheduler(time.Hour),
		lmStudio: &lmStudioUIStub{status: http.StatusOK, body: `{}`},
		clock:    &fakeClock{t: start2026},
	}
	fixture.tracker = scheduler.NewSessionTracker(30*time.Minute, fixture.clock.now)
	models := &stubModelService{models: []entity.Model{
		{Name: "qwen", DisplayName: "Qwen", Type: "llm", LoadedInstanceIDs: []string{"qwen"}},
		{Name: "nomic", DisplayName: "Nomic", Type: "embedding"},
	}}

	controller := NewUIController(fixture.sched, fixture.tracker, models, fixture.lmStudio, true, fixture.clock.now)
	engine := gin.New()
	engine.GET("/state", controller.State)
	engine.POST("/pause", controller.Pause)
	engine.POST("/resume", controller.Resume)
	engine.POST("/end-hold", controller.EndHold)
	engine.POST("/sessions/:key/stop", controller.StopSession)
	engine.POST("/sessions/:key/drop", controller.DropSession)
	engine.POST("/sessions/:key/prioritize", controller.PrioritizeSession)
	engine.POST("/models/load", controller.LoadModel)
	engine.POST("/models/unload", controller.UnloadModel)
	engine.POST("/wake", controller.Wake)
	fixture.engine = engine
	return fixture
}

func (fixture *uiFixture) do(method string, path string, body string) *httptest.ResponseRecorder {
	recorder := httptest.NewRecorder()
	fixture.engine.ServeHTTP(recorder, httptest.NewRequest(method, path, strings.NewReader(body)))
	return recorder
}

func (fixture *uiFixture) state(t *testing.T) uiState {
	t.Helper()
	recorder := fixture.do(http.MethodGet, "/state", "")
	if recorder.Code != http.StatusOK {
		t.Fatalf("state: %d %s", recorder.Code, recorder.Body.String())
	}
	var state uiState
	if err := json.Unmarshal(recorder.Body.Bytes(), &state); err != nil {
		t.Fatalf("decode state: %v", err)
	}
	return state
}

// enqueue starts a waiting request for key and waits for it to be queued.
func (fixture *uiFixture) enqueue(t *testing.T, req scheduler.Request) chan error {
	t.Helper()
	errs := make(chan error, 1)
	before := len(fixture.sched.Snapshot().Queue)
	fixture.tracker.Seen(req)
	go func() {
		release, err := fixture.sched.AcquireRequest(context.Background(), req)
		if err == nil {
			release(true)
		}
		errs <- err
	}()
	waitQueueLen(t, fixture.sched, before+1)
	return errs
}

func TestUIStateShowsSessionsInQueueOrder(t *testing.T) {
	fixture := newUIFixture(t)
	running := scheduler.Request{ID: "r1", Key: "sid:A", Model: "qwen", Path: "/v1/chat/completions", Client: "opencode/1", Preview: "refactor"}
	fixture.tracker.Seen(running)
	release, _ := fixture.sched.AcquireRequest(context.Background(), running)
	defer release(true)
	fixture.enqueue(t, scheduler.Request{ID: "b1", Key: "sid:B", Preview: "tests"})
	fixture.enqueue(t, scheduler.Request{ID: "c1", Key: "sid:C"})
	fixture.enqueue(t, scheduler.Request{ID: "b2", Key: "sid:B"})
	fixture.tracker.Seen(scheduler.Request{Key: "sid:D"})
	fixture.tracker.Finished("sid:D", scheduler.OutcomeToolCall)

	state := fixture.state(t)
	if !state.SchedulerEnabled || state.Paused {
		t.Errorf("enabled=%v paused=%v", state.SchedulerEnabled, state.Paused)
	}
	if state.Running == nil || state.Running.Session != "sid:A" || state.Running.Preview != "refactor" {
		t.Errorf("running = %+v", state.Running)
	}
	if len(state.Queue) != 3 || state.Queue[0].Session != "sid:B" || state.Queue[1].Session != "sid:C" || state.Queue[2].Position != 3 {
		t.Errorf("queue = %+v, want B, C, B with positions", state.Queue)
	}

	bySession := map[string]uiSession{}
	for _, session := range state.Sessions {
		bySession[session.Session] = session
	}
	if got := bySession["sid:A"]; got.State != "running" {
		t.Errorf("A = %+v, want running", got)
	}
	if got := bySession["sid:B"]; got.State != "waiting" || got.QueuePosition != 1 || got.WaitingRequests != 2 {
		t.Errorf("B = %+v, want waiting at #1 with 2 requests", got)
	}
	if got := bySession["sid:C"]; got.State != "waiting" || got.QueuePosition != 2 {
		t.Errorf("C = %+v, want waiting at #2", got)
	}
	if got := bySession["sid:D"]; got.State != "idle" || got.LastOutcome != "tool call" {
		t.Errorf("D = %+v, want idle after a tool call", got)
	}
	if len(state.Models) != 2 || !state.Models[0].Loaded || state.Models[1].Loaded {
		t.Errorf("models = %+v, want qwen loaded and nomic not", state.Models)
	}
}

func TestUIStateReportsHold(t *testing.T) {
	fixture := newUIFixture(t)
	release, _ := fixture.sched.AcquireRequest(context.Background(), scheduler.Request{Key: "sid:A"})
	fixture.tracker.Seen(scheduler.Request{Key: "sid:A"})
	fixture.enqueue(t, scheduler.Request{ID: "b1", Key: "sid:B"})
	release(false)

	state := fixture.state(t)
	if state.Hold == nil || state.Hold.Session != "sid:A" {
		t.Fatalf("hold = %+v, want A holding", state.Hold)
	}
	for _, session := range state.Sessions {
		if session.Session == "sid:A" && session.State != "holding" {
			t.Errorf("A state = %q, want holding", session.State)
		}
	}
}

// A session pruned from the tracker while still queued (a long pause) must still show.
func TestUIStateIncludesQueuedSessionsMissingFromTracker(t *testing.T) {
	fixture := newUIFixture(t)
	release, _ := fixture.sched.AcquireRequest(context.Background(), scheduler.Request{Key: "sid:A"})
	defer release(true)
	go fixture.sched.AcquireRequest(context.Background(), scheduler.Request{ID: "x", Key: "sid:untracked"})
	waitQueueLen(t, fixture.sched, 1)

	found := false
	for _, session := range fixture.state(t).Sessions {
		found = found || (session.Session == "sid:untracked" && session.State == "waiting")
	}
	if !found {
		t.Error("queued session missing from the sessions list")
	}
}

// The page polls every second; LM Studio must be asked at most every 5 seconds.
func TestUIStateRefreshesHostAtMostEveryFiveSeconds(t *testing.T) {
	fixture := newUIFixture(t)

	fixture.state(t)
	fixture.state(t)
	fixture.clock.advance(4 * time.Second)
	fixture.state(t)
	if fixture.lmStudio.fetchCalls != 1 {
		t.Errorf("fetch calls = %d within 5s, want 1", fixture.lmStudio.fetchCalls)
	}
	fixture.clock.advance(2 * time.Second)
	fixture.state(t)
	if fixture.lmStudio.fetchCalls != 2 {
		t.Errorf("fetch calls = %d after 6s, want 2", fixture.lmStudio.fetchCalls)
	}
}

func TestUIStateReportsHostReachability(t *testing.T) {
	fixture := newUIFixture(t)
	if !fixture.state(t).Host.Reachable {
		t.Error("host unreachable although the fetch succeeded")
	}

	fixture.lmStudio.fetchErr = &exceptions.WrappedError{Message: "dial timeout"}
	fixture.clock.advance(6 * time.Second)
	state := fixture.state(t)
	if state.Host.Reachable {
		t.Error("host reachable although the fetch failed")
	}
	if len(state.Models) != 2 {
		t.Errorf("models = %+v, want the stored models while the host sleeps", state.Models)
	}
}

func TestUIPauseResume(t *testing.T) {
	fixture := newUIFixture(t)
	if code := fixture.do(http.MethodPost, "/pause", "").Code; code != http.StatusOK {
		t.Fatalf("pause: %d", code)
	}
	if !fixture.state(t).Paused {
		t.Error("not paused after pause")
	}
	fixture.do(http.MethodPost, "/resume", "")
	if fixture.state(t).Paused {
		t.Error("still paused after resume")
	}
}

func TestUISessionActions(t *testing.T) {
	fixture := newUIFixture(t)
	stopped := make(chan struct{})
	release, _ := fixture.sched.AcquireRequest(context.Background(), scheduler.Request{Key: "sid:A", Cancel: func() { close(stopped) }})
	defer release(true)
	bErr := fixture.enqueue(t, scheduler.Request{ID: "b1", Key: "sid:B"})
	fixture.enqueue(t, scheduler.Request{ID: "c1", Key: "sid:C"})

	if code := fixture.do(http.MethodPost, "/sessions/sid:C/prioritize", "").Code; code != http.StatusOK {
		t.Errorf("prioritize: %d", code)
	}
	if queue := fixture.sched.Snapshot().Queue; queue[0].Key != "sid:C" {
		t.Errorf("queue head = %s, want sid:C", queue[0].Key)
	}

	if code := fixture.do(http.MethodPost, "/sessions/sid:B/drop", "").Code; code != http.StatusOK {
		t.Errorf("drop: %d", code)
	}
	if err := <-bErr; !errors.Is(err, scheduler.ErrCancelled) {
		t.Errorf("B err = %v, want ErrCancelled", err)
	}

	if code := fixture.do(http.MethodPost, "/sessions/sid:A/stop", "").Code; code != http.StatusOK {
		t.Errorf("stop: %d", code)
	}
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Error("running request not stopped")
	}
}

func TestUISessionActionsOnUnknownSessionAre404(t *testing.T) {
	fixture := newUIFixture(t)
	for _, action := range []string{"stop", "drop", "prioritize"} {
		if code := fixture.do(http.MethodPost, "/sessions/sid:nobody/"+action, "").Code; code != http.StatusNotFound {
			t.Errorf("%s on unknown session: %d, want 404", action, code)
		}
	}
	if code := fixture.do(http.MethodPost, "/end-hold", "").Code; code != http.StatusConflict {
		t.Errorf("end-hold without a hold: %d, want 409", code)
	}
}

func TestUIModelActions(t *testing.T) {
	fixture := newUIFixture(t)

	if code := fixture.do(http.MethodPost, "/models/load", `{"model":"nomic"}`).Code; code != http.StatusOK {
		t.Errorf("load: %d", code)
	}
	if fixture.lmStudio.gotPath != "/api/v1/models/load" || fixture.lmStudio.gotBody != `{"model":"nomic"}` {
		t.Errorf("load sent %s %s", fixture.lmStudio.gotPath, fixture.lmStudio.gotBody)
	}

	if code := fixture.do(http.MethodPost, "/models/unload", `{"instance_id":"qwen"}`).Code; code != http.StatusOK {
		t.Errorf("unload: %d", code)
	}
	if fixture.lmStudio.gotPath != "/api/v1/models/unload" || fixture.lmStudio.gotBody != `{"instance_id":"qwen"}` {
		t.Errorf("unload sent %s %s", fixture.lmStudio.gotPath, fixture.lmStudio.gotBody)
	}

	for _, body := range []string{`{}`, `{"model":""}`, `not json`} {
		if code := fixture.do(http.MethodPost, "/models/load", body).Code; code != http.StatusBadRequest {
			t.Errorf("load %s: %d, want 400", body, code)
		}
	}
}

// After a load or unload the next poll must show the new state, not a 5s-old one.
func TestUIModelActionForcesRefresh(t *testing.T) {
	fixture := newUIFixture(t)
	fixture.state(t)
	fixture.do(http.MethodPost, "/models/load", `{"model":"nomic"}`)
	fixture.state(t)
	if fixture.lmStudio.fetchCalls != 2 {
		t.Errorf("fetch calls = %d, want a refresh right after the load", fixture.lmStudio.fetchCalls)
	}
}

func TestUIModelActionRelaysUpstreamFailure(t *testing.T) {
	fixture := newUIFixture(t)

	fixture.lmStudio.status, fixture.lmStudio.body = http.StatusNotFound, `{"error":{"message":"model not found"}}`
	recorder := fixture.do(http.MethodPost, "/models/load", `{"model":"ghost"}`)
	if recorder.Code != http.StatusBadGateway || !strings.Contains(recorder.Body.String(), "model not found") {
		t.Errorf("upstream 404: %d %s, want 502 with the message", recorder.Code, recorder.Body.String())
	}

	fixture.lmStudio.upstreamErr = errors.New("dial tcp: i/o timeout")
	recorder = fixture.do(http.MethodPost, "/models/unload", `{"instance_id":"qwen"}`)
	if recorder.Code != http.StatusBadGateway || !strings.Contains(recorder.Body.String(), "unreachable") {
		t.Errorf("host asleep: %d %s, want 502 saying it is unreachable", recorder.Code, recorder.Body.String())
	}
}

func TestUIWake(t *testing.T) {
	fixture := newUIFixture(t)
	if code := fixture.do(http.MethodPost, "/wake", "").Code; code != http.StatusOK || fixture.lmStudio.wakeCalls != 1 {
		t.Errorf("wake: %d, calls %d", code, fixture.lmStudio.wakeCalls)
	}

	fixture.lmStudio.wakeErr = errors.New("WOL is not enabled")
	recorder := fixture.do(http.MethodPost, "/wake", "")
	if recorder.Code != http.StatusBadRequest || !strings.Contains(recorder.Body.String(), "WOL is not enabled") {
		t.Errorf("wake disabled: %d %s, want 400 with the reason", recorder.Code, recorder.Body.String())
	}
}

// The list reads top-down like the scheduler: who runs, who holds, who waits (in queue
// order), then idle sessions, most recent first.
func TestUIStateOrdersSessionsByState(t *testing.T) {
	fixture := newUIFixture(t)
	fixture.tracker.Seen(scheduler.Request{Key: "sid:idle-old"})
	fixture.tracker.Finished("sid:idle-old", scheduler.OutcomeCompleted)
	fixture.clock.advance(time.Second)

	running := scheduler.Request{ID: "r1", Key: "sid:runner"}
	fixture.tracker.Seen(running)
	release, _ := fixture.sched.AcquireRequest(context.Background(), running)
	defer release(true)
	fixture.clock.advance(time.Second)
	fixture.enqueue(t, scheduler.Request{ID: "w1", Key: "sid:first-in-line"})
	fixture.clock.advance(time.Second)
	fixture.enqueue(t, scheduler.Request{ID: "w2", Key: "sid:second-in-line"})
	fixture.clock.advance(time.Second)
	fixture.tracker.Seen(scheduler.Request{Key: "sid:idle-new"})
	fixture.tracker.Finished("sid:idle-new", scheduler.OutcomeCompleted)

	var got []string
	for _, session := range fixture.state(t).Sessions {
		got = append(got, session.Session)
	}
	want := []string{"sid:runner", "sid:first-in-line", "sid:second-in-line", "sid:idle-new", "sid:idle-old"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("order = %v, want %v", got, want)
	}
}

// LM Studio can accept the connection and never answer (booting, loading a model).
// The host check must give up quickly instead of freezing every poll behind it.
func TestUIStateHostCheckTimesOut(t *testing.T) {
	fixture := newUIFixture(t)
	fixture.lmStudio.hang = true

	done := make(chan uiState, 1)
	go func() { done <- fixture.state(t) }()
	select {
	case state := <-done:
		if state.Host.Reachable {
			t.Error("a host that never answered is reported reachable")
		}
	case <-time.After(hostCheckTimeout + 2*time.Second):
		t.Fatal("state blocked on a host that never answers")
	}
}
