package service

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"fernandoglatz/openai-compatible-proxy/internal/core/common/utils"
	"fernandoglatz/openai-compatible-proxy/internal/core/common/utils/constants"
	"fernandoglatz/openai-compatible-proxy/internal/core/common/utils/exceptions"
	"fernandoglatz/openai-compatible-proxy/internal/core/common/utils/log"
	"fernandoglatz/openai-compatible-proxy/internal/core/entity"
	"fernandoglatz/openai-compatible-proxy/internal/core/model/dto"
	"fernandoglatz/openai-compatible-proxy/internal/core/port/service"
	"fernandoglatz/openai-compatible-proxy/internal/infrastructure/api"
	"fernandoglatz/openai-compatible-proxy/internal/infrastructure/config"

	"github.com/gin-gonic/gin"
)

// LMStudioService handles interaction with LM Studio and model persistence
type LMStudioService struct {
	lmStudioAPI  *api.LMStudioAPI
	modelService service.IModelService
}

// NewLMStudioService creates a new instance of LMStudioService
func NewLMStudioService(lmStudioAPI *api.LMStudioAPI, modelService service.IModelService) *LMStudioService {
	return &LMStudioService{
		lmStudioAPI:  lmStudioAPI,
		modelService: modelService,
	}
}

// FetchAndSaveModels fetches models from LM Studio and saves them to the database
func (service *LMStudioService) FetchAndSaveModels(ctx context.Context) *exceptions.WrappedError {
	log.Info(ctx).Msg("Starting to fetch models from LM Studio")

	models, err := service.lmStudioAPI.GetModels(ctx)
	if err != nil {
		log.Error(ctx).Msg(fmt.Sprintf("Failed to get models from LM Studio: %v", err))
		return &exceptions.WrappedError{
			Message:   "failed to get models from LM Studio",
			BaseError: exceptions.GenericError,
			Error:     err,
		}
	}

	log.Info(ctx).Msg(fmt.Sprintf("Fetched %d models from LM Studio. Saving to database", len(models)))

	// Get all existing models from the database
	allExistingModels, getAllErr := service.modelService.GetAll(ctx)
	if getAllErr != nil {
		log.Error(ctx).Msg(fmt.Sprintf("Failed to get existing models: %v", getAllErr))
		return getAllErr
	}

	// Convert dto.LMStudioModel to internal Model entity
	internalModels := make([]entity.Model, len(models))
	for i, lmModel := range models {
		internalModels[i] = service.convertToInternalModel(lmModel)
	}

	// Create a map of LM Studio model IDs for quick lookup
	lmStudioModelIDs := make(map[string]bool)
	for _, model := range internalModels {
		lmStudioModelIDs[model.Name] = true
	}

	// Save each model to database
	for _, model := range internalModels {
		err := service.saveModel(ctx, model)
		if err != nil {
			log.Error(ctx).Msg(fmt.Sprintf("Failed to save model %s: %v", model.ID, err))
			// Continue with other models instead of failing completely
			continue
		}
	}

	log.Info(ctx).Msg(fmt.Sprintf("Successfully saved %d models to database", len(internalModels)))

	// Remove models from database that no longer exist in LM Studio
	for _, existingModel := range allExistingModels {
		if !lmStudioModelIDs[existingModel.Name] {
			log.Info(ctx).Msg(fmt.Sprintf("Removing model %s from database as it no longer exists in LM Studio", existingModel.Name))
			err := service.modelService.Remove(ctx, existingModel)
			if err != nil {
				log.Error(ctx).Msg(fmt.Sprintf("Failed to remove model %s: %v", existingModel.Name, err))
				// Continue with other models instead of failing completely
				continue
			}
		}
	}

	log.Info(ctx).Msg("Finished synchronizing database with LM Studio models")
	return nil
}

// convertToInternalModel converts LMStudioModel to internal Model entity
func (service *LMStudioService) convertToInternalModel(lmModel dto.LMStudioModel) entity.Model {
	model := entity.Model{
		Name:              lmModel.ID,
		Object:            lmModel.Object,
		Type:              lmModel.Type,
		Publisher:         lmModel.Publisher,
		Arch:              lmModel.Arch,
		CompatibilityType: lmModel.CompatibilityType,
		Quantization:      lmModel.Quantization,
		State:             lmModel.State,
		MaxContextLength:  lmModel.MaxContextLength,
		DisplayName:       lmModel.DisplayName,
		SizeBytes:         lmModel.SizeBytes,
		ParamsString:      lmModel.ParamsString,
		Capabilities:      lmModel.Capabilities,
		LoadedInstanceIDs: lmModel.LoadedInstanceIDs,
	}

	return model
}

// saveModel saves a single model to the database
func (service *LMStudioService) saveModel(ctx context.Context, model entity.Model) error {
	// Check if model already exists by name
	existingModel, err := service.modelService.GetByName(ctx, model.Name)
	if err == nil {
		model.ID = existingModel.ID               // Preserve existing ID
		model.CreatedAt = existingModel.CreatedAt // Preserve original creation date
	}

	// Save the model to database
	err = service.modelService.Save(ctx, &model)
	if err != nil {
		return fmt.Errorf("failed to save model %s: %v", model.Name, err)
	}

	return nil
}

// isConnectionError checks if the error is related to connection issues
func (service *LMStudioService) isConnectionError(err error) bool {
	if err == nil {
		return false
	}

	errStr := strings.ToLower(err.Error())
	return strings.Contains(errStr, "connection refused") ||
		strings.Contains(errStr, "no such host") ||
		strings.Contains(errStr, "dial tcp") ||
		strings.Contains(errStr, "i/o timeout") ||
		strings.Contains(errStr, "connection timed out") ||
		strings.Contains(errStr, "network is unreachable")
}

// tryWakeOnLAN attempts to wake the LM Studio host using WOL
func (service *LMStudioService) tryWakeOnLAN(ctx context.Context) error {
	wolConfig := config.ApplicationConfig.LMStudio.WOL

	if !wolConfig.Enabled {
		return fmt.Errorf("WOL is not enabled")
	}

	if wolConfig.MacAddress == "" || wolConfig.MacAddress == "00:00:00:00:00:00" {
		return fmt.Errorf("WOL MAC address not configured")
	}

	log.Info(ctx).Msg("LM Studio host appears to be offline. Attempting Wake-on-LAN...")

	err := utils.WakeOnLAN(ctx, wolConfig.MacAddress, wolConfig.BroadcastAddress)
	if err != nil {
		log.Error(ctx).Msg(fmt.Sprintf("Failed to send WOL packet: %v", err))
		return err
	}

	return nil
}

// doRequestWithWOL executes an HTTP request with automatic WOL retry on connection failure
func (service *LMStudioService) doRequestWithWOL(ctx context.Context, req *http.Request) (*http.Response, error) {
	// First attempt
	resp, err := service.lmStudioAPI.DoRequest(ctx, req)
	if err == nil {
		return resp, nil
	}

	// Check if it's a connection error and WOL is enabled
	if !service.isConnectionError(err) {
		return nil, err
	}

	wolConfig := config.ApplicationConfig.LMStudio.WOL
	if !wolConfig.Enabled {
		return nil, err
	}

	// Try WOL
	wolErr := service.tryWakeOnLAN(ctx)
	if wolErr != nil {
		log.Warn(ctx).Msg(fmt.Sprintf("WOL attempt failed: %v", wolErr))
		return nil, err
	}

	// Get retry configuration
	maxRetries := wolConfig.MaxRetries
	if maxRetries < 1 {
		maxRetries = 3 // Default to 3 retries
	}

	retryWait := wolConfig.RetryWait
	if retryWait == 0 {
		retryWait = 5 * time.Second // Default to 5 seconds
	}

	// Retry the request with configured retries and wait time
	for attempt := 1; attempt <= maxRetries; attempt++ {
		log.Info(ctx).Msg(fmt.Sprintf("Waiting %v before retry attempt %d/%d...", retryWait, attempt, maxRetries))
		time.Sleep(retryWait)

		resp, err = service.lmStudioAPI.DoRequest(ctx, req)
		if err == nil {
			log.Info(ctx).Msg(fmt.Sprintf("Successfully connected to LM Studio after WOL (attempt %d/%d)", attempt, maxRetries))
			return resp, nil
		}

		// Check if it's still a connection error
		if !service.isConnectionError(err) {
			// Different error type, stop retrying
			break
		}
	}

	log.Error(ctx).Msg(fmt.Sprintf("Failed to connect to LM Studio even after WOL and %d retry attempts", maxRetries))
	return nil, err
}

// DoUpstreamRequest sends body to LM Studio at path, authenticated with LM Studio's
// own key and with Wake-on-LAN retries, and returns the response as-is (error
// statuses included). The caller must close the response body. It serves callers
// that translate the response instead of streaming it verbatim, like the Ollama API.
func (service *LMStudioService) DoUpstreamRequest(ctx context.Context, method string, path string, body []byte) (*http.Response, error) {
	req, err := service.newUpstreamRequest(ctx, method, path, body)
	if err != nil {
		return nil, err
	}
	return service.doRequestWithWOL(ctx, req)
}

// DoUpstreamRequestNoWake is DoUpstreamRequest without Wake-on-LAN: a sleeping host
// fails fast instead of being woken. The dashboard's model actions use it, since only
// its explicit Wake button may wake the host.
func (service *LMStudioService) DoUpstreamRequestNoWake(ctx context.Context, method string, path string, body []byte) (*http.Response, error) {
	req, err := service.newUpstreamRequest(ctx, method, path, body)
	if err != nil {
		return nil, err
	}
	return service.lmStudioAPI.DoRequest(ctx, req)
}

// WakeHost sends the Wake-on-LAN magic packet to the LM Studio host.
func (service *LMStudioService) WakeHost(ctx context.Context) error {
	return service.tryWakeOnLAN(ctx)
}

func (service *LMStudioService) newUpstreamRequest(ctx context.Context, method string, path string, body []byte) (*http.Request, error) {
	url := service.lmStudioAPI.GetBaseURL() + path
	log.Info(ctx).Msg(fmt.Sprintf("Sending %s request to LM Studio: %s", method, url))

	req, err := http.NewRequestWithContext(ctx, method, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}

	req.Header.Set("Content-Type", "application/json")
	apiKey := config.ApplicationConfig.LMStudio.APIKey
	if utils.IsNotEmptyStr(apiKey) {
		req.Header.Set(constants.AUTHORIZATION, constants.BEARER_PREFIX+apiKey)
	}
	return req, nil
}

// ProxyRequestStreaming forwards a request to LM Studio API with streaming support
func (service *LMStudioService) ProxyRequestStreaming(ctx context.Context, ginCtx *gin.Context, method string, path string, requestBody []byte, headers http.Header) error {
	log.Info(ctx).Msg(fmt.Sprintf("Proxying %s request to LM Studio at path: %s", method, path))

	// Construct URL - using the base URL from LMStudioAPI. The raw (already-encoded) query
	// string is preserved verbatim: most proxied endpoints are POSTs with a body and never
	// carry one, but GET /api/v1/models/download/status identifies its job by query
	// parameter, so dropping it silently breaks that endpoint.
	url := fmt.Sprintf("%s%s", service.lmStudioAPI.GetBaseURL(), path)
	if rawQuery := ginCtx.Request.URL.RawQuery; rawQuery != "" {
		url = fmt.Sprintf("%s?%s", url, rawQuery)
	}
	log.Info(ctx).Msg(fmt.Sprintf("Forwarding request to: %s", url))

	// Create HTTP request
	req, err := http.NewRequestWithContext(ctx, method, url, bytes.NewBuffer(requestBody))
	if err != nil {
		log.Error(ctx).Msg(fmt.Sprintf("Failed to create request: %v", err))
		return err
	}

	// Copy headers from the original request, dropping the caller credentials (Bearer
	// or Anthropic-style x-api-key) so the proxy tokens are never exposed to LM Studio
	for key, values := range headers {
		if strings.EqualFold(key, constants.AUTHORIZATION) || strings.EqualFold(key, constants.X_API_KEY) {
			continue
		}

		for _, value := range values {
			req.Header.Add(key, value)
		}
	}

	// Authenticate against LM Studio with its own configured key
	apiKey := config.ApplicationConfig.LMStudio.APIKey
	if utils.IsNotEmptyStr(apiKey) {
		req.Header.Set(constants.AUTHORIZATION, constants.BEARER_PREFIX+apiKey)
	}

	// Set content-type if not already set
	if req.Header.Get("Content-Type") == "" {
		req.Header.Set("Content-Type", "application/json")
	}

	// Send request to LM Studio with WOL support
	resp, err := service.doRequestWithWOL(ctx, req)
	if err != nil {
		log.Error(ctx).Msg(fmt.Sprintf("Failed to send request to LM Studio: %v", err))
		return err
	}
	defer resp.Body.Close()

	// Copy response headers to client
	for key, values := range resp.Header {
		for _, value := range values {
			ginCtx.Header(key, value)
		}
	}

	// Set the status code
	ginCtx.Status(resp.StatusCode)

	// Stream the response body
	// Use io.Copy to efficiently stream data from LM Studio to the client
	_, err = io.Copy(ginCtx.Writer, resp.Body)
	if err != nil {
		log.Error(ctx).Msg(fmt.Sprintf("Error streaming response: %v", err))
		return err
	}

	// Flush any buffered data
	if flusher, ok := ginCtx.Writer.(http.Flusher); ok {
		flusher.Flush()
	}

	log.Info(ctx).Msg("Successfully streamed response from LM Studio")
	return nil
}
