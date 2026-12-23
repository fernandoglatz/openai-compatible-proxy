package controller

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func metaOf(t *testing.T, body string) requestMeta {
	t.Helper()
	gin.SetMode(gin.TestMode)
	ginCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ginCtx.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))

	meta := readRequestMeta(ginCtx)

	restored, _ := io.ReadAll(ginCtx.Request.Body)
	if !bytes.Equal(restored, []byte(body)) {
		t.Errorf("body not restored: %q", restored)
	}
	return meta
}

func TestReadRequestMetaPreview(t *testing.T) {
	tests := []struct {
		name string
		body string
		want string
	}{
		{"chat: last user message", `{"messages":[{"role":"user","content":"first"},{"role":"assistant","content":"x"},{"role":"user","content":"second"},{"role":"tool","content":"result"}]}`, "second"},
		{"chat: content parts", `{"messages":[{"role":"user","content":[{"type":"text","text":"look at"},{"type":"image_url","image_url":{"url":"data:x"}},{"type":"text","text":"this"}]}]}`, "look at this"},
		{"anthropic: content blocks", `{"messages":[{"role":"user","content":[{"type":"tool_result","content":"ok"},{"type":"text","text":"continue"}]}]}`, "continue"},
		{"responses: input string", `{"input":"hello there"}`, "hello there"},
		{"responses: input items", `{"input":[{"role":"user","content":[{"type":"input_text","text":"from items"}]}]}`, "from items"},
		{"native chat: text items", `{"input":[{"type":"text","content":"native text"}]}`, "native text"},
		{"completions: prompt", `{"prompt":"Once upon"}`, "Once upon"},
		{"completions: prompt array", `{"prompt":["first prompt","second"]}`, "first prompt"},
		{"whitespace collapsed", `{"prompt":"  a\n\n  b\tc  "}`, "a b c"},
		{"no user text", `{"messages":[{"role":"system","content":"sys"}]}`, ""},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := metaOf(t, test.body).Preview; got != test.want {
				t.Errorf("Preview = %q, want %q", got, test.want)
			}
		})
	}
}

func TestReadRequestMetaTruncatesPreviewTo100Runes(t *testing.T) {
	long := strings.Repeat("é", 150)
	got := metaOf(t, `{"prompt":"`+long+`"}`).Preview

	if n := len([]rune(got)); n != 101 || !strings.HasSuffix(got, "…") {
		t.Errorf("preview has %d runes (%q), want 100 + an ellipsis", n, got)
	}
}

func TestReadRequestMetaModelAndStream(t *testing.T) {
	meta := metaOf(t, `{"model":"qwen","stream":true,"messages":[]}`)
	if meta.Model != "qwen" || !meta.Stream {
		t.Errorf("meta = %+v, want model qwen and stream", meta)
	}
}

func TestReadRequestMetaInvalidBody(t *testing.T) {
	for _, body := range []string{``, `not json`, `[1,2]`, `{"model":42,"stream":"yes"}`} {
		if meta := metaOf(t, body); meta != (requestMeta{}) {
			t.Errorf("readRequestMeta(%q) = %+v, want empty", body, meta)
		}
	}
}
