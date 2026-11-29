package server

// 图像后处理异步投影的契约测试（image-adapter §3：创建 202 / 轮询状态词 / 只交付 URL）。

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/linguo2625469/workbuddy2api-panel/internal/auth"
	"github.com/linguo2625469/workbuddy2api-panel/internal/upstream"
)

type asyncImageMock struct {
	mu         sync.Mutex
	submitBody map[string]any
	submits    int
	polls      int
	// 按顺序控制响应
	submitStatus int
	submitResp   string
	pollResp     string
}

func newAsyncImageHandler(t *testing.T, m *asyncImageMock) *Handler {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		defer m.mu.Unlock()
		switch r.URL.Path {
		case "/v2/async/images/edits":
			m.submits++
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &m.submitBody)
			if m.submitStatus >= 400 {
				w.WriteHeader(m.submitStatus)
				_, _ = w.Write([]byte(`{"error":{"data":{"code":14018,"msg":"upstream detail must not leak"}}}`))
				return
			}
			_, _ = w.Write([]byte(m.submitResp))
		case "/v2/async/images/tasks":
			m.polls++
			_, _ = w.Write([]byte(m.pollResp))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	up := &upstream.Client{HTTP: srv.Client(), ChatBaseCN: srv.URL, WebBaseCN: srv.URL}
	p := testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at", ExpiresAt: 9999999999})
	return NewHandler(Config{Pool: p, Upstream: up})
}

func asyncPost(t *testing.T, h *Handler, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// 创建：202 + 只有 task_id；response_format 无条件改写为 url；data URI 前缀被剥掉。
func TestAsyncImageCreate(t *testing.T) {
	m := &asyncImageMock{submitResp: `{"code":0,"requestId":"r1","data":{"id":"t1","status":"queued","created_at":1795797587}}`}
	h := newAsyncImageHandler(t, m)

	rec := asyncPost(t, h, "/async/v1/images/generations",
		`{"model":"vod-image-erase","image":"data:image/png;base64,QUJD","prompt":"去水印","response_format":"b64_json"}`)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	var resp map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if len(resp) != 1 || resp["task_id"] != "t1" {
		t.Fatalf("创建响应只应有 task_id: %s", rec.Body)
	}
	if m.submits != 1 {
		t.Fatalf("上游提交次数=%d", m.submits)
	}
	if m.submitBody["model"] != "vod-image-erase" {
		t.Fatalf("model=%v", m.submitBody["model"])
	}
	if m.submitBody["response_format"] != "url" {
		t.Fatalf("response_format 必须改写成 url: %v", m.submitBody["response_format"])
	}
	imgs, ok := m.submitBody["image"].([]any)
	if !ok || len(imgs) != 1 || imgs[0] != "QUJD" {
		t.Fatalf("image 应为剥前缀后的 base64 数组: %#v", m.submitBody["image"])
	}
	if _, has := m.submitBody["image_url"]; has {
		t.Fatal("base64 载体不应同时出现 image_url")
	}
}

// URL 载体：走 image_url 直传，不下载。
func TestAsyncImageCreateURL(t *testing.T) {
	m := &asyncImageMock{submitResp: `{"code":0,"data":{"id":"t2","status":"queued"}}`}
	h := newAsyncImageHandler(t, m)
	rec := asyncPost(t, h, "/async/v1/images/generations",
		`{"model":"vod-image-matting","image":["https://a.example/x.png"]}`)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	urls, ok := m.submitBody["image_url"].([]any)
	if !ok || len(urls) != 1 || urls[0] != "https://a.example/x.png" {
		t.Fatalf("image_url=%#v", m.submitBody["image_url"])
	}
	if _, has := m.submitBody["image"]; has {
		t.Fatal("URL 载体不应同时出现 image")
	}
}

// 混合载体与缺字段：本地 400，且零上游调用。
func TestAsyncImageCreateRejects(t *testing.T) {
	cases := []struct{ name, body, wantMsg string }{
		{"缺 model", `{"image":"QUJD"}`, "model is required"},
		{"缺 image", `{"model":"vod-image-erase"}`, "image is required"},
		{"混合载体", `{"model":"vod-image-erase","image":["https://a/x.png","QUJD"]}`, "mixed image carriers"},
	}
	for _, c := range cases {
		m := &asyncImageMock{submitResp: `{"code":0,"data":{"id":"t","status":"queued"}}`}
		h := newAsyncImageHandler(t, m)
		rec := asyncPost(t, h, "/async/v1/images/generations", c.body)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: code=%d want 400", c.name, rec.Code)
			continue
		}
		var resp struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &resp)
		if resp.Error.Code != "InvalidParameter" || !strings.Contains(resp.Error.Message, c.wantMsg) {
			t.Errorf("%s: error=%+v", c.name, resp.Error)
		}
		if m.submits != 0 {
			t.Errorf("%s: 不应调用上游，实际 %d 次", c.name, m.submits)
		}
	}
}

// 轮询：queued → 202；completed → 200 succeeded + 只含 url；failed → 200 failure。
func TestAsyncImagePollStatuses(t *testing.T) {
	m := &asyncImageMock{submitResp: `{"code":0,"data":{"id":"t1","status":"queued"}}`}
	h := newAsyncImageHandler(t, m)
	if rec := asyncPost(t, h, "/async/v1/images/generations",
		`{"model":"vod-image-erase","image":"QUJD"}`); rec.Code != http.StatusAccepted {
		t.Fatalf("创建失败: %d %s", rec.Code, rec.Body)
	}

	poll := func(resp string) *httptest.ResponseRecorder {
		m.mu.Lock()
		m.pollResp = resp
		m.mu.Unlock()
		req := httptest.NewRequest(http.MethodGet, "/async/v1/images/generations/t1", nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	rec := poll(`{"code":0,"data":{"id":"t1","status":"in_progress"}}`)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("in_progress code=%d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `"status":"in_progress"`) {
		t.Fatalf("body=%s", rec.Body)
	}

	rec = poll(`{"code":0,"data":{"id":"t1","status":"completed","data":[{"url":"https://cdn/x.png"}],"usage":{"credit":0.68}}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("completed code=%d body=%s", rec.Code, rec.Body)
	}
	var ok struct {
		Status string           `json:"status"`
		Data   []map[string]any `json:"data"`
		Usage  map[string]any   `json:"usage"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &ok)
	if ok.Status != "succeeded" || len(ok.Data) != 1 || ok.Data[0]["url"] != "https://cdn/x.png" {
		t.Fatalf("completed body=%s", rec.Body)
	}
	if _, has := ok.Data[0]["b64_json"]; has {
		t.Fatal("异步产物不得含 b64_json")
	}

	rec = poll(`{"code":0,"data":{"id":"t1","status":"failed","error":{"message":"boom detail"}}}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"failure"`) {
		t.Fatalf("failed 必须 200 + failure: %d %s", rec.Code, rec.Body)
	}
	if strings.Contains(rec.Body.String(), "boom detail") {
		t.Fatal("失败信息不得回显上游原文")
	}
}

// 只回 b64 / 无产物：终态 failure，且码可区分。
func TestAsyncImagePollCarrier(t *testing.T) {
	m := &asyncImageMock{submitResp: `{"code":0,"data":{"id":"t1","status":"queued"}}`}
	h := newAsyncImageHandler(t, m)
	if rec := asyncPost(t, h, "/async/v1/images/generations",
		`{"model":"vod-image-erase","image":"QUJD"}`); rec.Code != http.StatusAccepted {
		t.Fatalf("创建失败: %d", rec.Code)
	}
	cases := []struct{ resp, wantCode string }{
		{`{"code":0,"data":{"id":"t1","status":"completed","data":[{"b64_json":"QUJD"}]}}`, "carrier_unavailable"},
		{`{"code":0,"data":{"id":"t1","status":"completed","data":[]}}`, "empty_result"},
	}
	for _, c := range cases {
		m.mu.Lock()
		m.pollResp = c.resp
		m.mu.Unlock()
		req := httptest.NewRequest(http.MethodGet, "/async/v1/images/generations/t1", nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"failure"`) {
			t.Fatalf("%s: %d %s", c.wantCode, rec.Code, rec.Body)
		}
		if !strings.Contains(rec.Body.String(), `"`+c.wantCode+`"`) {
			t.Fatalf("%s: body=%s", c.wantCode, rec.Body)
		}
	}
}

// 未知任务 404；上游 401 收敛为 502；429 透传 Retry-After。
func TestAsyncImageErrors(t *testing.T) {
	m := &asyncImageMock{submitResp: `{"code":0,"data":{"id":"t1","status":"queued"}}`}
	h := newAsyncImageHandler(t, m)

	req := httptest.NewRequest(http.MethodGet, "/async/v1/images/generations/nope", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("未知任务 code=%d", rec.Code)
	}

	m2 := &asyncImageMock{submitStatus: 401}
	h2 := newAsyncImageHandler(t, m2)
	rec = asyncPost(t, h2, "/async/v1/images/generations", `{"model":"vod-image-erase","image":"QUJD"}`)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("上游 401 必须 502，实际 %d body=%s", rec.Code, rec.Body)
	}
	if strings.Contains(rec.Body.String(), "must not leak") {
		t.Fatal("不得回显上游原文")
	}

	m3 := &asyncImageMock{submitStatus: 429}
	h3 := newAsyncImageHandler(t, m3)
	rec = asyncPost(t, h3, "/async/v1/images/generations", `{"model":"vod-image-erase","image":"QUJD"}`)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("429 code=%d", rec.Code)
	}
	var e struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &e)
	if e.Error.Code != "AccountRateLimitExceeded" {
		t.Fatalf("code=%s", e.Error.Code)
	}
}
