package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"fernandoglatz/openai-compatible-proxy/internal/core/common/utils/log"
	"fernandoglatz/openai-compatible-proxy/internal/core/ollama"

	"github.com/gin-gonic/gin"
)

// maxUpstreamErrorBytes bounds how much of an upstream error body is read to
// extract its message.
const maxUpstreamErrorBytes = 1 << 20

// @Tags	ollama
// @Summary	Chat with a model (Ollama API), translated to LM Studio's chat/completions
// @Accept	json
// @Produce	application/x-ndjson
// @Param	request	body	ollama.ChatRequest	true	"Ollama chat request"
// @Success	200	{object}	ollama.Response
// @Router	/api/chat [post]
func (controller *OllamaController) Chat(ginCtx *gin.Context) {
	ctx := GetContext(ginCtx)

	var request ollama.ChatRequest
	if err := decodeOllamaRequest(ginCtx, &request); err != nil {
		writeOllamaError(ginCtx, http.StatusBadRequest, err.Error())
		return
	}

	body, err := ollama.BuildChatCompletion(request)
	if err != nil {
		writeOllamaError(ginCtx, http.StatusBadRequest, err.Error())
		return
	}

	log.Info(ctx).Msg("Translating Ollama chat request to LM Studio")
	converter := ollama.NewChatConverter(request.Model, time.Now)
	controller.generate(ctx, ginCtx, ollama.ChatCompletionsPath, body, converter, request.IsStreaming())
}

// @Tags	ollama
// @Summary	Generate a completion (Ollama API), translated to LM Studio
// @Accept	json
// @Produce	application/x-ndjson
// @Param	request	body	ollama.GenerateRequest	true	"Ollama generate request"
// @Success	200	{object}	ollama.Response
// @Router	/api/generate [post]
func (controller *OllamaController) Generate(ginCtx *gin.Context) {
	ctx := GetContext(ginCtx)

	var request ollama.GenerateRequest
	if err := decodeOllamaRequest(ginCtx, &request); err != nil {
		writeOllamaError(ginCtx, http.StatusBadRequest, err.Error())
		return
	}
	if request.Model == "" {
		writeOllamaError(ginCtx, http.StatusBadRequest, "model is required")
		return
	}

	if request.IsLoadOnly() {
		log.Info(ctx).Msg("Answering Ollama load request; LM Studio loads models on first use")
		response := ollama.LoadResponse(request.Model, time.Now())
		if request.IsStreaming() {
			ginCtx.Header("Content-Type", "application/x-ndjson")
			ginCtx.Status(http.StatusOK)
			writeNDJSON(ginCtx, response)
			return
		}
		ginCtx.JSON(http.StatusOK, response)
		return
	}

	path, body, err := ollama.BuildGenerate(request)
	if err != nil {
		writeOllamaError(ginCtx, http.StatusBadRequest, err.Error())
		return
	}

	log.Info(ctx).Msg("Translating Ollama generate request to LM Studio")
	converter := ollama.NewGenerateConverter(request.Model, time.Now)
	controller.generate(ctx, ginCtx, path, body, converter, request.IsStreaming())
}

// generate sends the translated body upstream and answers with NDJSON chunks or, when
// the client asked for "stream": false, one aggregated JSON object.
func (controller *OllamaController) generate(ctx context.Context, ginCtx *gin.Context, path string, body []byte, converter *ollama.Converter, streaming bool) {
	resp, err := controller.lmStudioService.DoUpstreamRequest(ctx, http.MethodPost, path, body)
	if err != nil {
		log.Error(ctx).Msg(fmt.Sprintf("Failed to reach LM Studio: %v", err))
		writeOllamaError(ginCtx, http.StatusBadGateway, "failed to reach LM Studio: "+err.Error())
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		errorBody, _ := io.ReadAll(io.LimitReader(resp.Body, maxUpstreamErrorBytes))
		message := ollama.ErrorMessage(errorBody)
		log.Warn(ctx).Msg(fmt.Sprintf("LM Studio answered %d: %s", resp.StatusCode, message))
		writeOllamaError(ginCtx, resp.StatusCode, message)
		return
	}

	if !streaming {
		response, err := converter.Aggregate(resp.Body)
		if err != nil {
			log.Error(ctx).Msg(fmt.Sprintf("Failed to read LM Studio response: %v", err))
			writeOllamaError(ginCtx, http.StatusBadGateway, streamErrorMessage(err))
			return
		}
		ginCtx.JSON(http.StatusOK, response)
		return
	}

	ginCtx.Header("Content-Type", "application/x-ndjson")
	ginCtx.Status(http.StatusOK)

	clientGone := false
	err = converter.Stream(resp.Body, func(chunk ollama.Response) error {
		if err := writeNDJSON(ginCtx, chunk); err != nil {
			clientGone = true
			return err
		}
		return nil
	})
	if err == nil {
		return
	}

	if clientGone {
		log.Info(ctx).Msg(fmt.Sprintf("Ollama client went away mid-stream: %v", err))
		return
	}

	// The 200 is already committed, so the failure is reported in-band, as Ollama does.
	log.Error(ctx).Msg(fmt.Sprintf("LM Studio stream failed: %v", err))
	writeNDJSON(ginCtx, gin.H{"error": streamErrorMessage(err)})
}

func decodeOllamaRequest(ginCtx *gin.Context, target any) error {
	body, err := io.ReadAll(ginCtx.Request.Body)
	if err != nil {
		return errors.New("failed to read request body")
	}
	if err := json.Unmarshal(body, target); err != nil {
		return errors.New("invalid request body: " + err.Error())
	}
	return nil
}

// writeNDJSON writes value as one NDJSON line and flushes it to the client.
func writeNDJSON(ginCtx *gin.Context, value any) error {
	line, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if _, err := ginCtx.Writer.Write(append(line, '\n')); err != nil {
		return err
	}
	ginCtx.Writer.Flush()
	return nil
}

// writeOllamaError answers with Ollama's error shape, {"error": "..."}.
func writeOllamaError(ginCtx *gin.Context, status int, message string) {
	ginCtx.JSON(status, gin.H{"error": message})
}

func streamErrorMessage(err error) string {
	var upstreamErr *ollama.UpstreamError
	if errors.As(err, &upstreamErr) {
		return upstreamErr.Message
	}
	return err.Error()
}
