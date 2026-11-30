package server

// DeepSeek Search/Fetch 适配面的黑盒式测试（与 conformance.md 的 P0/P1/P2/P5 对应）。
// 上游用 httptest 假服务，只断言 HTTP 行为，不绑实现细节。

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/linguo2625469/workbuddy2api-panel/internal/auth"
	"github.com/linguo2625469/workbuddy2api-panel/internal/upstream"
)

const adapterSearchBody = `{"query":"deepseek","type":"text2text","provider":"0",
"results":[
 {"title":"DeepSeek","url":"https://deepseek.com/","snippet":"官网","site":"深度求索","favicon":"https://cdn/f.ico"},
 {"title":"重复项","url":"https://deepseek.com/?utm_source=x","snippet":"同一页面"},
 {"title":"第二条","url":"https://example.com/a","snippet":"摘要二"},
 {"title":"无站点","url":"https://example.org/b","snippet":""}
],"total_results":4}`

func adapterTestHandler(t *testing.T, up *upstream.Client, apiKey string) *Handler {
	t.Helper()
	p := testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at", ExpiresAt: 9999999999})
	return NewHandler(Config{Pool: p, Upstream: up, APIKey: apiKey})
}

func adapterPost(t *testing.T, h *Handler, path, body string, hdr map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func decodeAdapterJSON(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("响应不是 JSON: %v body=%s", err, rec.Body)
	}
	return m
}

func assertAdapterErrorShape(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	m := decodeAdapterJSON(t, rec)
	errObj, ok := m["error"].(map[string]any)
	if !ok {
		t.Fatalf("缺少 error 对象: %s", rec.Body)
	}
	var keys []string
	for k := range errObj {
		keys = append(keys, k)
	}
	if len(keys) != 4 {
		t.Fatalf("error 键数=%d want 4: %v", len(keys), keys)
	}
	for _, k := range []string{"message", "type", "param", "code"} {
		if _, ok := errObj[k]; !ok {
			t.Fatalf("error 缺键 %q: %v", k, keys)
		}
	}
	if errObj["param"] != nil {
		t.Fatalf("param 必须为 null，实际 %v", errObj["param"])
	}
}

// P0 形状：顶层只有 results；每条 10 个字段且类型正确；默认 content 为空。
func TestSearchAdapterShape(t *testing.T) {
	var gotMax float64
	up := newSearchUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotMax, _ = body["max_results"].(float64)
		_, _ = w.Write([]byte(adapterSearchBody))
	})
	h := adapterTestHandler(t, up, "")

	rec := adapterPost(t, h, "/v1/tools/search", `{"query":"deepseek"}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	m := decodeAdapterJSON(t, rec)
	if len(m) != 1 || m["results"] == nil {
		t.Fatalf("顶层只应有 results: %s", rec.Body)
	}
	items := m["results"].([]any)
	// 4 条里第 2 条与第 1 条同页（仅 utm 不同），去重后剩 3 条。
	if len(items) != 3 {
		t.Fatalf("去重后条数=%d want 3: %s", len(items), rec.Body)
	}
	wantKeys := map[string]bool{
		"rerank_score": true, "title": true, "url": true, "snippet": true,
		"summary": true, "content": true, "site_name": true, "site_icon": true,
		"date": true, "authority": true,
	}
	for i, raw := range items {
		item := raw.(map[string]any)
		if len(item) != len(wantKeys) {
			t.Fatalf("第 %d 条字段数=%d want 10: %v", i, len(item), item)
		}
		for k := range wantKeys {
			if _, ok := item[k]; !ok {
				t.Fatalf("第 %d 条缺字段 %q", i, k)
			}
		}
		if item["content"] != "" {
			t.Fatalf("need_content=false 时 content 必须为空串，实际 %v", item["content"])
		}
		if item["date"] != nil {
			t.Fatalf("date 必须为 null，实际 %v", item["date"])
		}
		if item["authority"].(float64) != -1 {
			t.Fatalf("authority 必须为 -1，实际 %v", item["authority"])
		}
		if item["rerank_score"].(float64) != 0 {
			t.Fatalf("无分数时 rerank_score 必须为 0，实际 %v", item["rerank_score"])
		}
		snippet := item["snippet"].(string)
		summary := item["summary"].(string)
		if n := len([]rune(snippet)); n > 200 {
			t.Fatalf("snippet 超过 200 字: %d", n)
		}
		if !strings.HasPrefix(summary, strings.TrimSuffix(snippet, "…")) {
			t.Fatalf("summary 应包含完整摘录且以 snippet 为前缀: %q vs %q", snippet, summary)
		}
	}
	if gotMax != 10 {
		t.Fatalf("未指定 count 时应传上游默认 10，实际 %v", gotMax)
	}
	if got := rec.Header().Get("X-Search-Adapter-Provider"); got != searchAdapterProvider {
		t.Fatalf("provider 头=%q", got)
	}
	if got := rec.Header().Get("X-Search-Adapter-Version"); got == "" {
		t.Fatal("缺少 version 头")
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control=%q", got)
	}
	if got := rec.Header().Get("X-Request-Id"); got == "" {
		t.Fatal("缺少 X-Request-Id")
	}
	// 摘录拆分后不再有 summary_fallback；无降级时该头必须缺席。
	if got := rec.Header().Get("X-Search-Adapter-Degraded"); got != "" {
		t.Fatalf("degraded=%q 应为空（无降级）", got)
	}
}

// P1 严格性：类型/范围/Content-Type/方法/路径。
func TestSearchAdapterStrictValidation(t *testing.T) {
	up := newSearchUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(adapterSearchBody))
	})
	h := adapterTestHandler(t, up, "")

	long := strings.Repeat("a", 129)
	cases := []struct{ name, body string }{
		{"空白查询", `{"query":"   "}`},
		{"超长查询", `{"query":"` + long + `"}`},
		{"count 下界", `{"query":"x y","count":0}`},
		{"count 上界", `{"query":"x y","count":51}`},
		{"count 字符串", `{"query":"x y","count":"5"}`},
		{"count 浮点", `{"query":"x y","count":5.0}`},
		{"need_content 字符串", `{"query":"x y","need_content":"true"}`},
		{"ori_question 空串", `{"query":"x y","ori_question":""}`},
		{"localization null", `{"query":"x y","localization":null}`},
		{"非法 JSON", `{not json`},
		{"缺 query", `{"count":3}`},
	}
	for _, c := range cases {
		rec := adapterPost(t, h, "/v1/tools/search", c.body, nil)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: code=%d want 400 body=%s", c.name, rec.Code, rec.Body)
			continue
		}
		assertAdapterErrorShape(t, rec)
	}

	// Content-Type 不是 JSON
	req := httptest.NewRequest(http.MethodPost, "/v1/tools/search", strings.NewReader(`{"query":"x y"}`))
	req.Header.Set("Content-Type", "text/plain")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("text/plain code=%d want 400", rec.Code)
	}
	assertAdapterErrorShape(t, rec)

	// 方法不允许
	req = httptest.NewRequest(http.MethodGet, "/v1/tools/search", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET code=%d want 405", rec.Code)
	}
	assertAdapterErrorShape(t, rec)

	// 未知路径（同前缀）
	rec = adapterPost(t, h, "/v1/tools/searc", `{"query":"x y"}`, nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("未知路径 code=%d want 404", rec.Code)
	}
	assertAdapterErrorShape(t, rec)

	// 未知字段必须被忽略
	rec = adapterPost(t, h, "/v1/tools/search", `{"query":"x y","unknown_field":1}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("未知字段 code=%d want 200 body=%s", rec.Code, rec.Body)
	}
}

// P2 降级报码：运算符/本地化/原始问题/count 上限。
func TestSearchAdapterDegradedCodes(t *testing.T) {
	up := newSearchUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(adapterSearchBody))
	})
	h := adapterTestHandler(t, up, "")

	body := `{"query":"site:a.com OR -site:b.com lang:zh,en after:2025-01-01 before:2026-01-01 deepseek",
		"count":50,"ori_question":"原始问题","localization":"1.2.3.4"}`
	rec := adapterPost(t, h, "/v1/tools/search", body, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	got := rec.Header().Get("X-Search-Adapter-Degraded")
	want := []string{
		"after_forwarded", "before_forwarded", "count_limited", "exclude_site_forwarded",
		"lang_forwarded", "localization_ignored", "ori_question_ignored",
		"site_forwarded",
	}
	if got != strings.Join(want, ",") {
		t.Fatalf("degraded=%q\nwant=%q", got, strings.Join(want, ","))
	}
	// 排序 + 去重
	parts := strings.Split(got, ",")
	for i := 1; i < len(parts); i++ {
		if parts[i-1] >= parts[i] {
			t.Fatalf("降级码未按字典序去重: %v", parts)
		}
	}
}

// 空区间短路：after 晚于 before 直接空结果，不打上游。
func TestSearchAdapterEmptyRange(t *testing.T) {
	var calls int32
	up := newSearchUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		_, _ = w.Write([]byte(adapterSearchBody))
	})
	h := adapterTestHandler(t, up, "")

	rec := adapterPost(t, h, "/v1/tools/search",
		`{"query":"after:2026 before:2025 deepseek"}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d", rec.Code)
	}
	m := decodeAdapterJSON(t, rec)
	if got := len(m["results"].([]any)); got != 0 {
		t.Fatalf("空区间应返回 0 条，实际 %d", got)
	}
	if atomic.LoadInt32(&calls) != 0 {
		t.Fatal("空区间不应调用上游")
	}
}

// need_content=true：逐条补正文；失败项留空并报 content_unavailable。
func TestSearchAdapterNeedContent(t *testing.T) {
	up := newSearchUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/agenttool/v1/search":
			_, _ = w.Write([]byte(`{"query":"q","results":[
				{"title":"A","url":"https://a.example/x","snippet":"sa"},
				{"title":"B","url":"https://b.example/y","snippet":"sb"}]}`))
		case "/agenttool/v1/webfetch":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if strings.Contains(body["url"].(string), "a.example") {
				_, _ = w.Write([]byte(`{"url":"https://a.example/x","title":"A","content":"# A\n正文"}`))
				return
			}
			_, _ = w.Write([]byte(`{"url":"https://b.example/y","content":""}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	h := adapterTestHandler(t, up, "")

	rec := adapterPost(t, h, "/v1/tools/search", `{"query":"q q","need_content":true}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	m := decodeAdapterJSON(t, rec)
	items := m["results"].([]any)
	if items[0].(map[string]any)["content"] != "# A\n正文" {
		t.Fatalf("第一条正文缺失: %v", items[0])
	}
	if items[1].(map[string]any)["content"] != "" {
		t.Fatalf("第二条无正文应为空: %v", items[1])
	}
	if got := rec.Header().Get("X-Search-Adapter-Degraded"); !strings.Contains(got, "content_unavailable") {
		t.Fatalf("degraded=%q 应含 content_unavailable", got)
	}
}

// Fetch：URL 校验（400/403）、空正文 404、成功形状。
func TestFetchAdapter(t *testing.T) {
	up := newSearchUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if strings.Contains(body["url"].(string), "empty") {
			_, _ = w.Write([]byte(`{"url":"https://empty.example/","content":""}`))
			return
		}
		if strings.Contains(body["url"].(string), "big") {
			huge := strings.Repeat("x", searchAdapterPageMaxBytes+1)
			raw, _ := json.Marshal(map[string]any{"url": "https://big.example/", "content": huge})
			_, _ = w.Write(raw)
			return
		}
		_, _ = w.Write([]byte(`{"url":"https://example.com/","title":"Example","content":"# Hi"}`))
	})
	h := adapterTestHandler(t, up, "")

	bad := []struct {
		body   string
		status int
		code   string
	}{
		{`{"url":"ftp://example.com/x"}`, 400, "invalid_request_error"},
		{`{"url":"https:///x"}`, 400, "invalid_request_error"},
		{`{"url":"https://u:p@example.com/"}`, 400, "invalid_request_error"},
		{`{"url":"https://exa\u0000mple.com/"}`, 400, "invalid_request_error"},
		{`{"url":123}`, 400, "invalid_request_error"},
		{`{"url":"http://127.0.0.1/"}`, 403, "fetch_private_address"},
		{`{"url":"http://169.254.169.254/"}`, 403, "fetch_private_address"},
		{`{"url":"http://[::1]/"}`, 403, "fetch_private_address"},
		{`{"url":"http://example.com:8080/"}`, 403, "fetch_forbidden"},
	}
	for _, c := range bad {
		rec := adapterPost(t, h, "/v1/tools/fetch", c.body, nil)
		if rec.Code != c.status {
			t.Errorf("body=%s code=%d want %d", c.body, rec.Code, c.status)
			continue
		}
		m := decodeAdapterJSON(t, rec)
		if got := m["error"].(map[string]any)["code"]; got != c.code {
			t.Errorf("body=%s code=%v want %s", c.body, got, c.code)
		}
	}

	rec := adapterPost(t, h, "/v1/tools/fetch", `{"url":"https://example.com/"}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("success code=%d body=%s", rec.Code, rec.Body)
	}
	m := decodeAdapterJSON(t, rec)
	if len(m) != 2 || m["title"] != "Example" || m["content"] != "# Hi" {
		t.Fatalf("fetch 响应形状不符: %s", rec.Body)
	}

	rec = adapterPost(t, h, "/v1/tools/fetch", `{"url":"https://empty.example/"}`, nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("空正文 code=%d want 404 body=%s", rec.Code, rec.Body)
	}
	m = decodeAdapterJSON(t, rec)
	if got := m["error"].(map[string]any)["code"]; got != "fetch_no_content" {
		t.Fatalf("code=%v want fetch_no_content", got)
	}

	rec = adapterPost(t, h, "/v1/tools/fetch", `{"url":"https://big.example/"}`, nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("超大正文 code=%d want 404 body=%s", rec.Code, rec.Body)
	}
	m = decodeAdapterJSON(t, rec)
	if got := m["error"].(map[string]any)["code"]; got != "fetch_content_too_large" {
		t.Fatalf("code=%v want fetch_content_too_large", got)
	}
}

// 上游 401/403 绝不能变成北向 401/403；429 透传限流语义。
func TestSearchAdapterUpstreamErrorMapping(t *testing.T) {
	cases := []struct {
		status int
		want   int
		code   string
	}{
		{401, 500, "upstream_authentication_error"},
		{403, 500, "upstream_authentication_error"},
		{429, 429, "upstream_rate_limit"},
		{500, 500, "upstream_service_error"},
	}
	for _, c := range cases {
		up := newSearchUpstream(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(c.status)
			_, _ = w.Write([]byte(`{"msg":"upstream detail that must not leak","token":"secret"}`))
		})
		h := adapterTestHandler(t, up, "")
		rec := adapterPost(t, h, "/v1/tools/search", `{"query":"x y"}`, nil)
		if rec.Code != c.want {
			t.Errorf("upstream=%d code=%d want %d", c.status, rec.Code, c.want)
			continue
		}
		m := decodeAdapterJSON(t, rec)
		errObj := m["error"].(map[string]any)
		if errObj["code"] != c.code {
			t.Errorf("upstream=%d code=%v want %s", c.status, errObj["code"], c.code)
		}
		if strings.Contains(rec.Body.String(), "must not leak") || strings.Contains(rec.Body.String(), "secret") {
			t.Errorf("错误体泄露了上游原文: %s", rec.Body)
		}
	}
}

// 北向鉴权：401 必须带 WWW-Authenticate: Bearer。
func TestSearchAdapterAuth(t *testing.T) {
	up := newSearchUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(adapterSearchBody))
	})
	h := adapterTestHandler(t, up, "k")

	rec := adapterPost(t, h, "/v1/tools/search", `{"query":"x y"}`, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("code=%d want 401", rec.Code)
	}
	if got := rec.Header().Get("WWW-Authenticate"); !strings.Contains(got, "Bearer") {
		t.Fatalf("WWW-Authenticate=%q", got)
	}
	assertAdapterErrorShape(t, rec)

	rec = adapterPost(t, h, "/v1/tools/search", `{"query":"x y"}`,
		map[string]string{"Authorization": "Bearer k"})
	if rec.Code != http.StatusOK {
		t.Fatalf("带正确密钥 code=%d body=%s", rec.Code, rec.Body)
	}
}

// X-Request-Id 入站回显。
func TestSearchAdapterRequestID(t *testing.T) {
	up := newSearchUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(adapterSearchBody))
	})
	h := adapterTestHandler(t, up, "")
	rec := adapterPost(t, h, "/v1/tools/search", `{"query":"x y"}`,
		map[string]string{"X-Request-Id": "probe-1"})
	if got := rec.Header().Get("X-Request-Id"); got != "probe-1" {
		t.Fatalf("X-Request-Id=%q want probe-1", got)
	}
}

// 长摘录拆分：summary 保原文，snippet 按句子边界截到 200 字内。
func TestSplitAdapterSnippet(t *testing.T) {
	long := strings.Repeat("这是一句测试文本。", 60) // 540 字，含句末标点
	snippet, summary := splitAdapterSnippet(long)
	if summary != long {
		t.Fatal("summary 必须是上游原文")
	}
	if n := len([]rune(snippet)); n > 200 {
		t.Fatalf("snippet 超长: %d", n)
	}
	if !strings.HasSuffix(snippet, "。") {
		t.Fatalf("snippet 应在句末标点处截断: %q", snippet)
	}
	if !strings.HasPrefix(summary, snippet) {
		t.Fatal("snippet 必须是 summary 的前缀")
	}

	// 无标点的长文本：截断并加省略号
	noPunct := strings.Repeat("测", 300)
	s2, _ := splitAdapterSnippet(noPunct)
	if n := len([]rune(s2)); n != adapterSnippetMax {
		t.Fatalf("无标点时应截到 %d 字（含省略号），实际 %d", adapterSnippetMax, n)
	}
	if !strings.HasSuffix(s2, "…") {
		t.Fatal("无标点截断应带省略号")
	}

	short := "短摘要"
	s3, sum3 := splitAdapterSnippet(short)
	if s3 != short || sum3 != short {
		t.Fatalf("短文本不应改动: %q %q", s3, sum3)
	}
}

// 抓取标题：上游把站点名当标题时，用正文首个 H1 兜底；正常标题不动。
func TestFetchAdapterTitleFallback(t *testing.T) {
	cases := []struct{ name, upstreamTitle, content, want string }{
		{"站点名标题", "微信公众平台", "**标题**: 微信公众平台\n\n# 真正的文章标题\n正文", "真正的文章标题"},
		{"空标题", "", "# 正文标题\n正文", "正文标题"},
		{"正常标题不动", "Example Domain", "# Example Domain\n正文", "Example Domain"},
		{"无 H1 保留原值", "微信公众平台", "只有正文没有标题", "微信公众平台"},
	}
	for _, c := range cases {
		if got := pickAdapterTitle(c.upstreamTitle, c.content); got != c.want {
			t.Errorf("%s: got %q want %q", c.name, got, c.want)
		}
	}
}

// P4：上游 2xx 但 body 不是合法信封 → 500 upstream_invalid_response。
// 这条路径此前与连接层失败共用裸 error，被误报成 upstream_network_error，
// 把「上游实现变更」误导成「网络问题」。
func TestSearchAdapterMalformedResponse(t *testing.T) {
	up := newSearchUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{not json`))
	})
	h := adapterTestHandler(t, up, "")
	rec := adapterPost(t, h, "/v1/tools/search", `{"query":"x y"}`, nil)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("code=%d want 500 body=%s", rec.Code, rec.Body)
	}
	m := decodeAdapterJSON(t, rec)
	if got := m["error"].(map[string]any)["code"]; got != "upstream_invalid_response" {
		t.Fatalf("code=%v want upstream_invalid_response", got)
	}
	assertAdapterErrorShape(t, rec)
}

// Fetch 的目标侧错误有独立码：目标 404 不是上游服务故障。
func TestFetchAdapterTargetNotFound(t *testing.T) {
	up := newSearchUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"msg":"page not found"}`))
	})
	h := adapterTestHandler(t, up, "")
	rec := adapterPost(t, h, "/v1/tools/fetch", `{"url":"https://missing.example/"}`, nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("code=%d want 404 body=%s", rec.Code, rec.Body)
	}
	m := decodeAdapterJSON(t, rec)
	if got := m["error"].(map[string]any)["code"]; got != "fetch_not_found" {
		t.Fatalf("code=%v want fetch_not_found", got)
	}
}

// Fetch 的连接层失败 → 404 fetch_unavailable（可重试），不是 500。
func TestFetchAdapterUnavailable(t *testing.T) {
	// 127.0.0.1:1 是稳定拒绝的连接目标：不依赖外部网络。
	dead := "http://127.0.0.1:1"
	up := &upstream.Client{HTTP: http.DefaultClient, ChatBaseCN: dead, BillingBaseCN: dead}
	h := adapterTestHandler(t, up, "")
	rec := adapterPost(t, h, "/v1/tools/fetch", `{"url":"https://example.com/"}`, nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("code=%d want 404 body=%s", rec.Code, rec.Body)
	}
	m := decodeAdapterJSON(t, rec)
	if got := m["error"].(map[string]any)["code"]; got != "fetch_unavailable" {
		t.Fatalf("code=%v want fetch_unavailable", got)
	}
}

// 超时归因：父预算到期才是 deadline_exceeded；单次调用超时是 upstream_timeout。
func TestAdapterTimeoutAttribution(t *testing.T) {
	expired, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	live, cancelLive := context.WithTimeout(context.Background(), time.Minute)
	defer cancelLive()

	timeoutFail := &searchFailure{status: http.StatusServiceUnavailable, err: context.DeadlineExceeded}
	if !adapterTotalBudgetExhausted(timeoutFail, expired) {
		t.Fatal("父 ctx 已到期时应判定为总预算耗尽")
	}
	if adapterTotalBudgetExhausted(timeoutFail, live) {
		t.Fatal("父 ctx 仍活着时不得判定为总预算耗尽（那是单次 upstream_timeout）")
	}
	if adapterTotalBudgetExhausted(&searchFailure{err: errors.New("dial failed")}, expired) {
		t.Fatal("非超时错误不得判定为预算耗尽")
	}
	if adapterTotalBudgetExhausted(nil, expired) {
		t.Fatal("nil failure 不得判定为预算耗尽")
	}
}
