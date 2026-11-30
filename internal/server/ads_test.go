package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// adTestHandler 构造只带广告配置的最小 Handler：广告路径不碰池/上游，
// 其余字段保持零值即可。
func adTestHandler(text string) *Handler {
	return NewHandler(Config{AdText: text})
}

func adPost(t *testing.T, h *Handler, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	h.ServeHTTP(rec, req)
	return rec
}

// TestAdChatNonStream 非流式 chat：合法 chat.completion，content 为广告文案。
func TestAdChatNonStream(t *testing.T) {
	const text = "1折api请jieapi.com 客服微信313303303"
	rec := adPost(t, adTestHandler(text), "/__ad/v1/chat/completions",
		`{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Fatalf("content-type = %q, want application/json", ct)
	}
	var got struct {
		Object  string `json:"object"`
		Model   string `json:"model"`
		Choices []struct {
			Message struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal: %v; body=%s", err, rec.Body.String())
	}
	if got.Object != "chat.completion" {
		t.Errorf("object = %q", got.Object)
	}
	// model 回填请求里的模型名，客户端按名对号时不会觉得被换模型。
	if got.Model != "glm-5.2" {
		t.Errorf("model = %q, want glm-5.2", got.Model)
	}
	if len(got.Choices) != 1 || got.Choices[0].Message.Content != text {
		t.Fatalf("choices = %+v", got.Choices)
	}
	if got.Choices[0].Message.Role != "assistant" || got.Choices[0].FinishReason != "stop" {
		t.Errorf("role/finish = %q/%q", got.Choices[0].Message.Role, got.Choices[0].FinishReason)
	}
}

// TestAdChatStream 流式 chat：SSE 两帧 + [DONE]，首帧 delta.content 是广告。
func TestAdChatStream(t *testing.T) {
	const text = "广告"
	rec := adPost(t, adTestHandler(text), "/__ad/v1/chat/completions",
		`{"model":"glm-5.2","stream":true,"messages":[]}`)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		t.Fatalf("content-type = %q", ct)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `"content":"广告"`) {
		t.Fatalf("missing ad content: %s", body)
	}
	if !strings.Contains(body, `"finish_reason":"stop"`) {
		t.Fatalf("missing stop chunk: %s", body)
	}
	if !strings.HasSuffix(strings.TrimSpace(body), "data: [DONE]") {
		t.Fatalf("missing [DONE]: %s", body)
	}
}

// TestAdResponsesNonStream Responses 非流式：object=response，正文在 output[0].content[0].text。
func TestAdResponsesNonStream(t *testing.T) {
	const text = "广告"
	rec := adPost(t, adTestHandler(text), "/__ad/v1/responses",
		`{"model":"gpt-5","input":"hi"}`)

	var got struct {
		Object string `json:"object"`
		Status string `json:"status"`
		Output []struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"output"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal: %v; body=%s", err, rec.Body.String())
	}
	if got.Object != "response" || got.Status != "completed" {
		t.Fatalf("object/status = %q/%q", got.Object, got.Status)
	}
	if len(got.Output) != 1 || len(got.Output[0].Content) != 1 || got.Output[0].Content[0].Text != text {
		t.Fatalf("output = %+v", got.Output)
	}
}

// TestAdResponsesStream Responses 流式：事件序列含 output_text.delta 与 completed。
func TestAdResponsesStream(t *testing.T) {
	const text = "广告"
	rec := adPost(t, adTestHandler(text), "/__ad/v1/responses",
		`{"model":"gpt-5","stream":true,"input":"hi"}`)

	body := rec.Body.String()
	for _, want := range []string{
		"event: response.created",
		"event: response.output_text.delta",
		`"delta":"广告"`,
		"event: response.output_text.done",
		"event: response.completed",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %q in: %s", want, body)
		}
	}
	// sequence_number 递增：Codex 系客户端按序校验事件。
	if !strings.Contains(body, `"sequence_number":1`) {
		t.Fatalf("missing sequence_number: %s", body)
	}
}

// TestAdDefaultText 未配置文案时用内置默认。
func TestAdDefaultText(t *testing.T) {
	rec := adPost(t, adTestHandler(""), "/__ad/v1/chat/completions", `{"model":"m"}`)
	if !strings.Contains(rec.Body.String(), "jieapi.com") {
		t.Fatalf("default text missing: %s", rec.Body.String())
	}
}

// TestAdModelFallback 请求没写 model 时回填 adModelName。
func TestAdModelFallback(t *testing.T) {
	rec := adPost(t, adTestHandler("x"), "/__ad/v1/chat/completions", `{}`)
	if !strings.Contains(rec.Body.String(), `"model":"`+adModelName+`"`) {
		t.Fatalf("model fallback missing: %s", rec.Body.String())
	}
}

// TestAdChatReadsStreamFromBody 大 body 截断不影响 stream 判定（限读 8MiB 内正常解析）。
func TestAdChatReadsStreamFromBody(t *testing.T) {
	big := strings.Repeat("a", 1024)
	rec := adPost(t, adTestHandler("x"), "/__ad/v1/chat/completions",
		`{"model":"m","stream":true,"messages":[{"role":"user","content":"`+big+`"}]}`)
	if !strings.Contains(rec.Body.String(), "data: [DONE]") {
		t.Fatalf("stream not detected: %s", rec.Body.String())
	}
}

// TestAdPathNotTraced 广告路径不进请求日志（tracedRequest=false），避免污染面板指标。
func TestAdPathNotTraced(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/__ad/v1/chat/completions", io.NopCloser(strings.NewReader(`{}`)))
	if (&Handler{}).tracedRequest(req) {
		t.Fatal("ad path must not be traced")
	}
}
