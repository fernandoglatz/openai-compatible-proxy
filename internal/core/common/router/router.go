package router

import (
	"context"
	_ "fernandoglatz/openai-compatible-proxy/docs"
	"fernandoglatz/openai-compatible-proxy/internal/controller"
	"fernandoglatz/openai-compatible-proxy/internal/core/common/utils/log"
	"fernandoglatz/openai-compatible-proxy/internal/core/scheduler"
	"fernandoglatz/openai-compatible-proxy/internal/core/service"
	"fernandoglatz/openai-compatible-proxy/internal/infrastructure/api"
	"fernandoglatz/openai-compatible-proxy/internal/infrastructure/config"
	"fernandoglatz/openai-compatible-proxy/internal/infrastructure/repository"
	"fernandoglatz/openai-compatible-proxy/internal/ui"
	"io/fs"
	"net/http"
	"path"
	"time"

	"github.com/gin-gonic/gin"
	swaggerFiles "github.com/swaggo/files"
	ginSwagger "github.com/swaggo/gin-swagger"
)

func Setup(ctx context.Context, engine *gin.Engine) {
	log.Info(ctx).Msg("Configuring routes")

	contextPath := config.ApplicationConfig.Server.ContextPath
	router := engine.Group(contextPath)

	modelRepository := repository.NewModelRepository()
	modelService := service.NewModelService(modelRepository)
	lmStudioAPI := api.NewLMStudioAPI()
	lmStudioService := service.NewLMStudioService(lmStudioAPI, modelService)
	lmStudioProxyController := controller.NewLMStudioProxyController(lmStudioService)
	lmStudioController := controller.NewLMStudioController(modelService, lmStudioService)
	lmStudioV1Controller := controller.NewLMStudioV1Controller(modelService, lmStudioService)
	ollamaController := controller.NewOllamaController(modelService, lmStudioService)
	openAIController := controller.NewOpenAIController(modelService, lmStudioService)

	healthController := controller.NewHealthController()

	// Built once and shared by every authenticated group: the constructor reports the
	// configured-token count, so calling it per group would repeat that line on startup.
	authenticationMiddleware := controller.AuthenticationMiddleware(ctx)

	// Rewrites a near-miss model name (repo name, display name, name:latest) to the
	// LM Studio id it unambiguously means, from the stored models. Runs after
	// authentication, so unauthenticated callers never touch the database.
	modelResolverMiddleware := controller.ModelResolverMiddleware(modelService, !config.ApplicationConfig.LMStudio.ExactModelIDs)

	// Built once and shared: one scheduler instance owns the serialization state for
	// every gated generation endpoint. Default the grace window if unset.
	schedulerCfg := config.ApplicationConfig.Scheduler
	if schedulerCfg.Enabled && schedulerCfg.IdleTimeout <= 0 {
		schedulerCfg.IdleTimeout = 10 * time.Second
	}
	requestScheduler := scheduler.NewScheduler(schedulerCfg.IdleTimeout)
	sessionTracker := scheduler.NewSessionTracker(30*time.Minute, time.Now)
	schedulerMiddleware := controller.SchedulerMiddleware(requestScheduler, sessionTracker, schedulerCfg)

	// OpenAI routes - authenticated, use middleware to handle /v1/models specifically before proxy
	routerV1 := router.Group("/v1")
	routerV1.Use(authenticationMiddleware)
	routerV1.Use(modelResolverMiddleware)
	routerV1.Use(func(c *gin.Context) {
		// Handle /v1/models specifically
		if c.Request.URL.Path == "/v1/models" && c.Request.Method == "GET" {
			openAIController.ListModels(c)
			c.Abort()
			return
		}
		c.Next()
	})
	routerV1.Use(schedulerMiddleware)
	// Proxy catches all /v1/* requests
	routerV1.Any("/*any", lmStudioProxyController.ProxyRequest)

	// Ollama API routes
	routerAPI := router.Group("/api")
	routerAPI.GET("/tags", ollamaController.GetTags)
	routerAPI.POST("/show", ollamaController.Show)
	routerAPI.GET("/version", ollamaController.GetVersion)
	// Generation routes run the model on the LM Studio host, so unlike the read-only
	// routes above they are authenticated, and serialized like every other generation.
	routerAPI.POST("/chat", authenticationMiddleware, modelResolverMiddleware, schedulerMiddleware, ollamaController.Chat)
	routerAPI.POST("/generate", authenticationMiddleware, modelResolverMiddleware, schedulerMiddleware, ollamaController.Generate)

	// LM Studio API routes - use middleware to handle specific routes before proxy
	routerAPIV0 := routerAPI.Group("/v0")
	routerAPIV0.Use(func(c *gin.Context) {
		// Handle specific /api/v0 routes
		if c.Request.Method == "GET" {
			if c.Request.URL.Path == "/api/v0/models" {
				lmStudioController.ListModels(c)
				c.Abort()
				return
			}
			// Handle /api/v0/models/:model pattern
			if len(c.Request.URL.Path) > 15 && c.Request.URL.Path[:15] == "/api/v0/models/" {
				// Extract the model parameter
				c.Params = append(c.Params, gin.Param{Key: "model", Value: c.Request.URL.Path[15:]})
				lmStudioController.GetModel(c)
				c.Abort()
				return
			}
		}
		c.Next()
	})
	// Proxy catches all remaining /api/v0/* requests
	routerAPIV0.Any("/*any", lmStudioProxyController.ProxyRequest)

	// LM Studio native v1 API routes (LM Studio 0.4.0+). Authenticated as a whole group:
	// unlike v0, this namespace exposes mutating endpoints (load, unload, download).
	routerAPIV1 := routerAPI.Group("/v1")
	routerAPIV1.Use(authenticationMiddleware)
	routerAPIV1.Use(modelResolverMiddleware)
	routerAPIV1.Use(interceptGet("/api/v1/models", lmStudioV1Controller.ListModels))
	routerAPIV1.Use(schedulerMiddleware)
	// Proxy catches chat, models/load, models/unload, models/download, models/download/status
	routerAPIV1.Any("/*any", lmStudioProxyController.ProxyRequest)

	registerDashboard(ctx, router, contextPath, requestScheduler, sessionTracker, modelService, lmStudioService, schedulerCfg.Enabled)

	router.GET("/health", healthController.Health)
	router.GET("/swagger-ui/*any", ginSwagger.WrapHandler(swaggerFiles.Handler))

	log.Info(ctx).Msg("Routes configured")
}

// registerDashboard serves the session dashboard under /ui: the static page is public
// (it holds no data), its API sits behind UIAuth, and state-changing calls also need
// the dashboard's action header. Without any auth configured, every /ui route is 404.
func registerDashboard(ctx context.Context, router *gin.RouterGroup, contextPath string, sched *scheduler.Scheduler, sessions *scheduler.SessionTracker, models *service.ModelService, lmStudio *service.LMStudioService, schedulerEnabled bool) {
	uiAuth, err := controller.NewUIAuth(config.ApplicationConfig.UI, time.Now)
	if err != nil {
		log.Fatal(ctx).Msg(err.Error())
	}
	uiAuth.SetCookiePath(path.Join("/", contextPath, "ui"))
	uiController := controller.NewUIController(sched, sessions, models, lmStudio, schedulerEnabled, time.Now)

	if uiAuth.Enabled() {
		log.Info(ctx).Msg("Session dashboard enabled at " + path.Join("/", contextPath, "ui") + "/")
	}

	dashboard := router.Group("/ui", func(ginCtx *gin.Context) {
		if !uiAuth.Enabled() {
			ginCtx.AbortWithStatus(http.StatusNotFound)
			return
		}
		ginCtx.Next()
	})
	router.GET("/ui", func(ginCtx *gin.Context) {
		if !uiAuth.Enabled() {
			ginCtx.AbortWithStatus(http.StatusNotFound)
			return
		}
		ginCtx.Redirect(http.StatusMovedPermanently, path.Join("/", contextPath, "ui")+"/")
	})
	dashboard.GET("/", serveDashboardFile("index.html"))
	dashboard.GET("/app.js", serveDashboardFile("app.js"))
	dashboard.GET("/style.css", serveDashboardFile("style.css"))

	api := dashboard.Group("/api")
	api.GET("/session", uiAuth.Session)
	api.POST("/login", uiAuth.Login)
	api.POST("/logout", uiAuth.Logout)

	protected := api.Group("", uiAuth.Middleware())
	protected.GET("/state", uiController.State)

	actions := protected.Group("", uiAuth.RequireActionHeader())
	actions.POST("/pause", uiController.Pause)
	actions.POST("/resume", uiController.Resume)
	actions.POST("/end-hold", uiController.EndHold)
	actions.POST("/sessions/:key/stop", uiController.StopSession)
	actions.POST("/sessions/:key/drop", uiController.DropSession)
	actions.POST("/sessions/:key/prioritize", uiController.PrioritizeSession)
	actions.POST("/models/load", uiController.LoadModel)
	actions.POST("/models/unload", uiController.UnloadModel)
	actions.POST("/wake", uiController.Wake)
}

var dashboardContentTypes = map[string]string{
	".html": "text/html; charset=utf-8",
	".js":   "text/javascript; charset=utf-8",
	".css":  "text/css; charset=utf-8",
}

func serveDashboardFile(name string) gin.HandlerFunc {
	content, err := fs.ReadFile(ui.Files(), name)
	if err != nil {
		panic("dashboard file missing from the build: " + name)
	}
	contentType := dashboardContentTypes[path.Ext(name)]

	return func(ginCtx *gin.Context) {
		ginCtx.Header("Cache-Control", "no-cache")
		ginCtx.Header("X-Content-Type-Options", "nosniff")
		ginCtx.Header("Content-Security-Policy", "default-src 'self'; frame-ancestors 'none'")
		ginCtx.Data(http.StatusOK, contentType, content)
	}
}
