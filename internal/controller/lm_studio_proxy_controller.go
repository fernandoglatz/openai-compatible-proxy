package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fernandoglatz/openai-compatible-proxy/internal/core/common/utils/log"
	"fernandoglatz/openai-compatible-proxy/internal/core/port/service"
	"fernandoglatz/openai-compatible-proxy/internal/core/scheduler"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
)

type LMStudioProxyController struct {
	lmStudioService service.ILMStudioService
}

func NewLMStudioProxyController(lmStudioService service.ILMStudioService) *LMStudioProxyController {
	return &LMStudioProxyController{
		lmStudioService: lmStudioService,
	}
}

func (controller *LMStudioProxyController) ProxyRequest(ginCtx *gin.Context) {
	ctx := GetContext(ginCtx)

	// Get the full path from the request (e.g., /v1/models, /v1/chat/completions)
	path := ginCtx.Request.URL.Path

	// Skip proxying for /v1/models - it's handled by OpenAIController
	if path == "/v1/models" || path == "/v1/models/" {
		ginCtx.Next()
		return
	}

	log.Info(ctx).Msg("Forwarding /v1 request to LM Studio")

	// Read the request body
	body, err := io.ReadAll(ginCtx.Request.Body)
	if err != nil {
		log.Error(ctx).Msg(fmt.Sprintf("Failed to read request body: %v", err))
		ginCtx.JSON(http.StatusBadRequest, gin.H{"error": "failed to read request body"})
		return
	}

	// Forward to LM Studio using the service's streaming proxy functionality
	err = controller.lmStudioService.ProxyRequestStreaming(ctx, ginCtx, ginCtx.Request.Method, path, body, ginCtx.Request.Header)
	if err != nil {
		log.Error(ctx).Msg(fmt.Sprintf("Failed to forward request to LM Studio: %v", err))
		reportProxyFailure(ctx, ginCtx, path)
		return
	}
}

// reportProxyFailure tells the client the request failed. Before anything was written
// that is a 502. Once an SSE stream has started, the status is gone: the failure is
// sent as a final SSE error event, naming a dashboard stop when that was the cause.
// A committed non-SSE body is left alone, since appending to it would only corrupt it.
func reportProxyFailure(ctx context.Context, ginCtx *gin.Context, path string) {
	if !ginCtx.Writer.Written() {
		ginCtx.JSON(http.StatusBadGateway, gin.H{"error": "failed to forward request to LM Studio"})
		return
	}

	if !strings.HasPrefix(ginCtx.Writer.Header().Get("Content-Type"), "text/event-stream") {
		return
	}

	message := "the LM Studio stream was interrupted"
	if errors.Is(context.Cause(ctx), scheduler.ErrStopped) {
		message = scheduler.ErrStopped.Error()
	}
	errorBody, _ := json.Marshal(gin.H{"error": message})
	if _, err := ginCtx.Writer.WriteString(sseErrorEvent(path, http.StatusBadGateway, errorBody)); err == nil {
		ginCtx.Writer.Flush()
	}
}
