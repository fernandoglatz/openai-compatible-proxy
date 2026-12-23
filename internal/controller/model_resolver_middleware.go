package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"fernandoglatz/openai-compatible-proxy/internal/core/common/utils/exceptions"
	"fernandoglatz/openai-compatible-proxy/internal/core/common/utils/log"
	"fernandoglatz/openai-compatible-proxy/internal/core/entity"
	"fernandoglatz/openai-compatible-proxy/internal/core/modelmatch"

	"github.com/gin-gonic/gin"
)

// modelLister is the slice of the model service the resolver needs: the models the
// last LM Studio sync stored, which stay readable while the LM Studio host sleeps.
type modelLister interface {
	GetAll(ctx context.Context) ([]entity.Model, *exceptions.WrappedError)
}

// modelDownloadPath is LM Studio's download endpoint, whose "model" names a model that
// is not installed yet: resolving it against the installed ones would be wrong.
const modelDownloadPath = "/models/download"

// ModelResolverMiddleware rewrites the "model" of a JSON request body to the LM
// Studio id it unambiguously refers to (see modelmatch.Resolve), so a client
// configured with a repo name, a display name or "name:latest" still reaches the
// model instead of getting LM Studio's misleading "No models loaded". A request whose
// model is already exact, cannot be resolved, or is not JSON passes through
// byte-for-byte. Disabled, it is a no-op.
func ModelResolverMiddleware(models modelLister, enabled bool) gin.HandlerFunc {
	return func(ginCtx *gin.Context) {
		if enabled && ginCtx.Request.Method == http.MethodPost && ginCtx.Request.Body != nil &&
			!strings.HasSuffix(ginCtx.Request.URL.Path, modelDownloadPath) {
			resolveRequestModel(ginCtx, models)
		}
		ginCtx.Next()
	}
}

func resolveRequestModel(ginCtx *gin.Context, models modelLister) {
	request := ginCtx.Request

	body, err := io.ReadAll(request.Body)
	request.Body.Close()
	request.Body = io.NopCloser(bytes.NewReader(body))
	if err != nil {
		return
	}

	// Decode only the model first: the full body may carry megabytes of images.
	var probe struct {
		Model json.RawMessage `json:"model"`
	}
	if json.Unmarshal(body, &probe) != nil || len(probe.Model) == 0 {
		return
	}
	var requested string
	if json.Unmarshal(probe.Model, &requested) != nil || requested == "" {
		return
	}

	ctx := GetContext(ginCtx)
	catalog, wrappedErr := models.GetAll(ctx)
	if wrappedErr != nil {
		log.Warn(ctx).Msg("Model resolution skipped, stored models unavailable: " + wrappedErr.Message)
		return
	}

	resolved, ok := modelmatch.Resolve(requested, catalog)
	if !ok || resolved == requested {
		return
	}

	rewritten, err := replaceModel(body, resolved)
	if err != nil {
		return
	}

	log.Info(ctx).Msg(fmt.Sprintf("Resolved model %q to LM Studio id %q", requested, resolved))
	request.Body = io.NopCloser(bytes.NewReader(rewritten))
	request.ContentLength = int64(len(rewritten))
	request.Header.Set("Content-Length", strconv.Itoa(len(rewritten)))
}

// replaceModel sets "model" in a JSON object body, keeping every other field's raw
// bytes as they were.
func replaceModel(body []byte, model string) ([]byte, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, err
	}

	encoded, err := json.Marshal(model)
	if err != nil {
		return nil, err
	}
	fields["model"] = encoded

	// json.Marshal would HTML-escape <, > and & in every copied field; prompts are
	// full of code, so keep them as the client sent them.
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(fields); err != nil {
		return nil, err
	}

	return bytes.TrimRight(out.Bytes(), "\n"), nil
}
