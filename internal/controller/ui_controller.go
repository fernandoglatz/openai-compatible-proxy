package controller

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"sort"
	"sync"
	"time"

	"fernandoglatz/openai-compatible-proxy/internal/core/common/utils/log"
	"fernandoglatz/openai-compatible-proxy/internal/core/port/service"
	"fernandoglatz/openai-compatible-proxy/internal/core/scheduler"

	"github.com/gin-gonic/gin"
)

// hostRefreshInterval bounds how often the dashboard asks LM Studio for its models;
// the page itself polls every second.
const hostRefreshInterval = 5 * time.Second

// hostCheckTimeout bounds one host check. LM Studio's own client timeout is meant for
// generations (often an hour), far too long for a poll that holds the refresh lock.
const hostCheckTimeout = 3 * time.Second

// UIController serves the session dashboard's state and actions.
type UIController struct {
	sched            *scheduler.Scheduler
	sessions         *scheduler.SessionTracker
	models           service.IModelService
	lmStudio         service.ILMStudioService
	schedulerEnabled bool
	now              func() time.Time

	refreshMu sync.Mutex
	checkedAt time.Time
	reachable bool
	stale     bool
}

func NewUIController(sched *scheduler.Scheduler, sessions *scheduler.SessionTracker, models service.IModelService, lmStudio service.ILMStudioService, schedulerEnabled bool, now func() time.Time) *UIController {
	return &UIController{sched: sched, sessions: sessions, models: models, lmStudio: lmStudio, schedulerEnabled: schedulerEnabled, now: now}
}

type uiState struct {
	Now              time.Time   `json:"now"`
	SchedulerEnabled bool        `json:"scheduler_enabled"`
	Paused           bool        `json:"paused"`
	Running          *uiRequest  `json:"running"`
	Hold             *uiHold     `json:"hold"`
	Queue            []uiRequest `json:"queue"`
	Sessions         []uiSession `json:"sessions"`
	Host             uiHost      `json:"host"`
	Models           []uiModel   `json:"models"`
}

type uiRequest struct {
	Position  int       `json:"position,omitempty"`
	Session   string    `json:"session"`
	RequestID string    `json:"request_id"`
	Model     string    `json:"model"`
	Path      string    `json:"path"`
	Client    string    `json:"client"`
	Preview   string    `json:"preview"`
	Since     time.Time `json:"since"`
}

type uiHold struct {
	Session string    `json:"session"`
	Until   time.Time `json:"until"`
}

type uiSession struct {
	Session         string    `json:"session"`
	State           string    `json:"state"`
	QueuePosition   int       `json:"queue_position,omitempty"`
	WaitingRequests int       `json:"waiting_requests,omitempty"`
	Client          string    `json:"client"`
	Model           string    `json:"model"`
	Path            string    `json:"path"`
	Preview         string    `json:"preview"`
	FirstSeen       time.Time `json:"first_seen"`
	LastSeen        time.Time `json:"last_seen"`
	Turns           int       `json:"turns"`
	LastOutcome     string    `json:"last_outcome"`
}

type uiHost struct {
	Reachable bool      `json:"reachable"`
	CheckedAt time.Time `json:"checked_at"`
}

type uiModel struct {
	ID          string   `json:"id"`
	DisplayName string   `json:"display_name"`
	Type        string   `json:"type"`
	Loaded      bool     `json:"loaded"`
	InstanceIDs []string `json:"instance_ids"`
}

// State answers the dashboard's poll: scheduler snapshot, sessions, host and models.
func (controller *UIController) State(ginCtx *gin.Context) {
	snapshot := controller.sched.Snapshot()
	state := uiState{
		Now:              controller.now(),
		SchedulerEnabled: controller.schedulerEnabled,
		Paused:           snapshot.Paused,
		Queue:            make([]uiRequest, 0, len(snapshot.Queue)),
		Host:             controller.refreshHost(ginCtx),
		Models:           controller.modelList(ginCtx),
	}
	if snapshot.Running != nil {
		running := toUIRequest(*snapshot.Running, 0)
		state.Running = &running
	}
	if snapshot.Hold != nil {
		state.Hold = &uiHold{Session: snapshot.Hold.Key, Until: snapshot.Hold.Until}
	}
	for i, entry := range snapshot.Queue {
		state.Queue = append(state.Queue, toUIRequest(entry, i+1))
	}
	state.Sessions = controller.sessionList(snapshot)

	ginCtx.JSON(http.StatusOK, state)
}

func toUIRequest(entry scheduler.Entry, position int) uiRequest {
	return uiRequest{
		Position: position, Session: entry.Key, RequestID: entry.ID, Model: entry.Model,
		Path: entry.Path, Client: entry.Client, Preview: entry.Preview, Since: entry.Since,
	}
}

// sessionList merges the tracker's sessions with the snapshot, which decides each
// session's state. Queued or running sessions the tracker no longer holds (pruned
// during a long pause) are still listed.
func (controller *UIController) sessionList(snapshot scheduler.Snapshot) []uiSession {
	positions := map[string]int{}
	waiting := map[string]int{}
	for i, entry := range snapshot.Queue {
		if _, seen := positions[entry.Key]; !seen {
			positions[entry.Key] = i + 1
		}
		waiting[entry.Key]++
	}

	stateOf := func(key string) string {
		switch {
		case snapshot.Running != nil && snapshot.Running.Key == key:
			return "running"
		case snapshot.Hold != nil && snapshot.Hold.Key == key:
			return "holding"
		case waiting[key] > 0:
			return "waiting"
		default:
			return "idle"
		}
	}

	sessions := make([]uiSession, 0)
	listed := map[string]bool{}
	for _, info := range controller.sessions.List() {
		listed[info.Key] = true
		sessions = append(sessions, uiSession{
			Session: info.Key, State: stateOf(info.Key), QueuePosition: positions[info.Key], WaitingRequests: waiting[info.Key],
			Client: info.Client, Model: info.Model, Path: info.Path, Preview: info.Preview,
			FirstSeen: info.FirstSeen, LastSeen: info.LastSeen, Turns: info.Turns, LastOutcome: string(info.LastOutcome),
		})
	}

	active := snapshot.Queue
	if snapshot.Running != nil {
		active = append([]scheduler.Entry{*snapshot.Running}, active...)
	}
	for _, entry := range active {
		if listed[entry.Key] {
			continue
		}
		listed[entry.Key] = true
		sessions = append(sessions, uiSession{
			Session: entry.Key, State: stateOf(entry.Key), QueuePosition: positions[entry.Key], WaitingRequests: waiting[entry.Key],
			Client: entry.Client, Model: entry.Model, Path: entry.Path, Preview: entry.Preview,
			FirstSeen: entry.Since, LastSeen: entry.Since,
		})
	}

	// Read top-down like the scheduler: running, holding, waiting in queue order, then
	// idle. The stable sort keeps the tracker's most-recent-first order among idle ones.
	rank := map[string]int{"running": 0, "holding": 1, "waiting": 2, "idle": 3}
	sort.SliceStable(sessions, func(i, j int) bool {
		if rank[sessions[i].State] != rank[sessions[j].State] {
			return rank[sessions[i].State] < rank[sessions[j].State]
		}
		return sessions[i].QueuePosition < sessions[j].QueuePosition
	})
	return sessions
}

// refreshHost asks LM Studio for its models at most every hostRefreshInterval, which
// also tells whether the host is up. It never wakes the host.
func (controller *UIController) refreshHost(ginCtx *gin.Context) uiHost {
	controller.refreshMu.Lock()
	defer controller.refreshMu.Unlock()

	now := controller.now()
	if controller.stale || controller.checkedAt.IsZero() || now.Sub(controller.checkedAt) >= hostRefreshInterval {
		checkCtx, cancel := context.WithTimeout(GetContext(ginCtx), hostCheckTimeout)
		controller.reachable = controller.lmStudio.FetchAndSaveModels(checkCtx) == nil
		cancel()
		controller.checkedAt = now
		controller.stale = false
	}
	return uiHost{Reachable: controller.reachable, CheckedAt: controller.checkedAt}
}

func (controller *UIController) modelList(ginCtx *gin.Context) []uiModel {
	stored, err := controller.models.GetAll(GetContext(ginCtx))
	models := make([]uiModel, 0, len(stored))
	if err != nil {
		return models
	}
	for _, model := range stored {
		instances := model.LoadedInstanceIDs
		if instances == nil {
			instances = []string{}
		}
		models = append(models, uiModel{
			ID: model.Name, DisplayName: model.DisplayName, Type: model.Type,
			Loaded: len(instances) > 0, InstanceIDs: instances,
		})
	}
	return models
}

func (controller *UIController) Pause(ginCtx *gin.Context) {
	controller.sched.Pause()
	log.Info(GetContext(ginCtx)).Msg("Scheduler paused from the dashboard")
	ginCtx.JSON(http.StatusOK, gin.H{"ok": true})
}

func (controller *UIController) Resume(ginCtx *gin.Context) {
	controller.sched.Resume()
	log.Info(GetContext(ginCtx)).Msg("Scheduler resumed from the dashboard")
	ginCtx.JSON(http.StatusOK, gin.H{"ok": true})
}

func (controller *UIController) EndHold(ginCtx *gin.Context) {
	if !controller.sched.EndHold() {
		ginCtx.JSON(http.StatusConflict, gin.H{"error": "no session is holding the model"})
		return
	}
	ginCtx.JSON(http.StatusOK, gin.H{"ok": true})
}

func (controller *UIController) StopSession(ginCtx *gin.Context) {
	controller.sessionAction(ginCtx, controller.sched.StopSession, "is not running")
}

func (controller *UIController) DropSession(ginCtx *gin.Context) {
	controller.sessionAction(ginCtx, controller.sched.DropSession, "has nothing waiting")
}

func (controller *UIController) PrioritizeSession(ginCtx *gin.Context) {
	controller.sessionAction(ginCtx, controller.sched.PrioritizeSession, "has nothing waiting")
}

func (controller *UIController) sessionAction(ginCtx *gin.Context, action func(string) bool, missing string) {
	key := ginCtx.Param("key")
	if !action(key) {
		ginCtx.JSON(http.StatusNotFound, gin.H{"error": "session " + key + " " + missing})
		return
	}
	log.Info(GetContext(ginCtx)).Msg("Dashboard action " + ginCtx.FullPath() + " on " + key)
	ginCtx.JSON(http.StatusOK, gin.H{"ok": true})
}

// LoadModel asks LM Studio to load {"model": id}, without waking the host.
func (controller *UIController) LoadModel(ginCtx *gin.Context) {
	var body struct {
		Model string `json:"model"`
	}
	if err := ginCtx.ShouldBindJSON(&body); err != nil || body.Model == "" {
		ginCtx.JSON(http.StatusBadRequest, gin.H{"error": "model is required"})
		return
	}
	controller.modelAction(ginCtx, "/api/v1/models/load", map[string]string{"model": body.Model})
}

// UnloadModel asks LM Studio to unload {"instance_id": id}, without waking the host.
func (controller *UIController) UnloadModel(ginCtx *gin.Context) {
	var body struct {
		InstanceID string `json:"instance_id"`
	}
	if err := ginCtx.ShouldBindJSON(&body); err != nil || body.InstanceID == "" {
		ginCtx.JSON(http.StatusBadRequest, gin.H{"error": "instance_id is required"})
		return
	}
	controller.modelAction(ginCtx, "/api/v1/models/unload", map[string]string{"instance_id": body.InstanceID})
}

func (controller *UIController) modelAction(ginCtx *gin.Context, path string, payload map[string]string) {
	body, _ := json.Marshal(payload)
	resp, err := controller.lmStudio.DoUpstreamRequestNoWake(GetContext(ginCtx), http.MethodPost, path, body)
	if err != nil {
		ginCtx.JSON(http.StatusBadGateway, gin.H{"error": "LM Studio unreachable (is the host asleep?): " + err.Error()})
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		errorBody, _ := io.ReadAll(io.LimitReader(resp.Body, maxUpstreamErrorBytes))
		ginCtx.JSON(http.StatusBadGateway, gin.H{"error": parseErrorBody(errorBody, resp.StatusCode).Message})
		return
	}

	controller.refreshMu.Lock()
	controller.stale = true
	controller.refreshMu.Unlock()
	ginCtx.JSON(http.StatusOK, gin.H{"ok": true})
}

// Wake sends the Wake-on-LAN magic packet to the LM Studio host.
func (controller *UIController) Wake(ginCtx *gin.Context) {
	if err := controller.lmStudio.WakeHost(GetContext(ginCtx)); err != nil {
		ginCtx.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	controller.refreshMu.Lock()
	controller.stale = true
	controller.refreshMu.Unlock()
	ginCtx.JSON(http.StatusOK, gin.H{"ok": true})
}
