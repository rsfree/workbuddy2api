// search_adapter.go DeepSeek Search / Fetch 北向适配面。
//
// 契约基准：DeepSeek `POST /v1/tools/search` 与 `POST /v1/tools/fetch`
// （https://api-docs.deepseek.com/guides/search/）。本文件只负责北向的
// 「形状 + 严格类型 + 归一化 + 降级报码 + 错误收口」，上游仍是 WorkBuddy
// agenttool（internal/upstream/search.go / fetch.go），选号/轮转/冷却复用
// rotateAgentTool，与 /v1/search/messages、/v1/fetch 同一条账号健康语义。
//
// 与既有入口的关系：/v1/search/messages 是 Anthropic Messages 形态，
// /v1/fetch 是本项目自定义形态，两者出口字段都不符合 DeepSeek 契约；
// 新入口不改变它们的行为，只新增两个规范路径。
//
// 能力声明（唯一权威：search-adapter/search-adapter-capabilities.json）：
//   - WorkBuddy 上游搜索只有 {query,type,max_results}，没有域名/语言/日期/
//     本地化/原始问题的结构化参数，因此这五项一律 forwarded/ignored 并报码；
//   - 上游只给一个 700–1024 字的长摘录：summary 取原文，snippet 按句子边界
//     截到 200 字内，因此不产生 summary_fallback；date=null，rerank_score=0
//     （0 同时表示未知与最低），authority=-1。
package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/linguo2625469/workbuddy2api-panel/internal/httpauth"
	"github.com/linguo2625469/workbuddy2api-panel/internal/session"
	"github.com/linguo2625469/workbuddy2api-panel/internal/upstream"
)

const (
	// searchAdapterVersion 适配面语义版本（响应头 X-Search-Adapter-Version）。
	// 语义变更（错误归因、预算口径、降级码含义）属 minor，必须与
	// search-adapter-capabilities.json 的 adapter_version 同步。
	searchAdapterVersion = "1.1.0"
	// searchAdapterProvider 上游身份（响应头 X-Search-Adapter-Provider）。
	searchAdapterProvider = "workbuddy"

	// searchAdapterBodyLimit 两个接口的请求体上限，契约固定 8 KiB。
	searchAdapterBodyLimit = 8 << 10
	// searchAdapterTotalBudget 单请求总预算：检索 + 正文补全共用。
	searchAdapterTotalBudget = 30 * time.Second
	// searchAdapterCallBudget 单次上游检索调用的硬上限（wire-contract §7）。
	// 与总预算分开：单次超时是 upstream_timeout，总预算耗尽是 deadline_exceeded，
	// 两者归因不同——合成一个 30s 会把「这一次调慢」误报成「整个请求没时间了」。
	searchAdapterCallBudget = 20 * time.Second
	// searchAdapterPageBudget 单页正文补全上限。
	searchAdapterPageBudget = 10 * time.Second
	// searchAdapterPageMaxBytes 单页正文上限，超出该页正文置空。
	searchAdapterPageMaxBytes = 1 << 20
	// searchAdapterResponseMaxBytes 单响应正文总量，超出从末位裁剪。
	searchAdapterResponseMaxBytes = 2 << 20

	searchAdapterMinCount     = 1
	searchAdapterMaxCount     = 50
	searchAdapterDefaultCount = 10
	searchAdapterMaxQuery     = 128
	searchAdapterMaxURLRunes  = 8192
)

// adapterSearchResult 北向单条结果。字段名/类型不可增删改（契约 §1）。
type adapterSearchResult struct {
	RerankScore float64 `json:"rerank_score"`
	Title       string  `json:"title"`
	URL         string  `json:"url"`
	Snippet     string  `json:"snippet"`
	Summary     string  `json:"summary"`
	Content     string  `json:"content"`
	SiteName    *string `json:"site_name"`
	SiteIcon    *string `json:"site_icon"`
	Date        *string `json:"date"`
	Authority   int     `json:"authority"`
}

// adapterSearchRequest 通过严格校验后的入参。
type adapterSearchRequest struct {
	query        string
	count        int
	oriQuestion  string
	localization string
	needContent  bool
}

// writeAdapterError 输出契约错误体：恰好 message/type/param/code 四个键，
// param 恒为 null。message 只描述状态，不回贴上游原文（防凭据/拓扑外泄）。
func writeAdapterError(w http.ResponseWriter, status int, code, msg string) {
	typ := "invalid_request_error"
	switch {
	case status == http.StatusUnauthorized:
		typ = "authentication_error"
	case status == http.StatusTooManyRequests:
		typ = "rate_limit_error"
	case status >= 500:
		typ = "api_error"
	case status == http.StatusForbidden:
		typ = "api_error"
	}
	writeJSON(w, status, map[string]any{
		"error": map[string]any{
			"message": msg,
			"type":    typ,
			"param":   nil,
			"code":    code,
		},
	})
}

// withSearchAdapterAuth 北向鉴权：401 必须带 WWW-Authenticate: Bearer（契约 P5）。
// 不复用 withAuth 的原因是后者输出 OpenAI 形态错误体且没有该响应头。
func (h *Handler) withSearchAdapterAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		h.setSearchAdapterHeaders(w, r)
		if !httpauth.VerifyBearer(r, h.loadLive().APIKey) {
			w.Header().Set("WWW-Authenticate", "Bearer")
			writeAdapterError(w, http.StatusUnauthorized, "invalid_api_key", "missing or invalid API key")
			return
		}
		next(w, r)
	}
}

// setSearchAdapterHeaders 设置契约要求的身份/追踪头。必须在写响应体之前调用。
func (h *Handler) setSearchAdapterHeaders(w http.ResponseWriter, r *http.Request) {
	hdr := w.Header()
	hdr.Set("X-Search-Adapter-Provider", searchAdapterProvider)
	hdr.Set("X-Search-Adapter-Version", searchAdapterVersion)
	hdr.Set("Cache-Control", "no-store")
	hdr.Set("X-Request-Id", adapterRequestID(r))
}

// adapterRequestID 入站 X-Request-Id 优先（去控制字符、限 128 字符），
// 其次复用请求日志 trace id，最后本地生成。
func adapterRequestID(r *http.Request) string {
	if v := sanitizeAdapterHeader(r.Header.Get("X-Request-Id")); v != "" {
		return v
	}
	if tr := requestTraceFromContext(r.Context()); tr != nil && tr.id != "" {
		return tr.id
	}
	return session.NewMessageID()
}

func sanitizeAdapterHeader(s string) string {
	s = strings.TrimSpace(s)
	var b strings.Builder
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			continue
		}
		b.WriteRune(r)
	}
	out := []rune(b.String())
	if len(out) > 128 {
		out = out[:128]
	}
	return string(out)
}

// setAdapterDegraded 写降级头：去重 + 字典序；无降级时不得出现该头。
func setAdapterDegraded(w http.ResponseWriter, codes map[string]bool) {
	if len(codes) == 0 {
		return
	}
	list := make([]string, 0, len(codes))
	for c := range codes {
		list = append(list, c)
	}
	sort.Strings(list)
	w.Header().Set("X-Search-Adapter-Degraded", strings.Join(list, ","))
}

// readAdapterBody 读取并解析请求体：Content-Type 必须是 application/json，
// 超过 8 KiB 返回 413，读体失败返回 408，非法 JSON 返回 400。
func readAdapterBody(w http.ResponseWriter, r *http.Request) (map[string]json.RawMessage, bool) {
	mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mt != "application/json" {
		writeAdapterError(w, http.StatusBadRequest, "invalid_request_error", "Content-Type must be application/json")
		return nil, false
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, searchAdapterBodyLimit+1))
	if err != nil {
		writeAdapterError(w, http.StatusRequestTimeout, "body_read_timeout", "failed to read request body")
		return nil, false
	}
	if len(raw) > searchAdapterBodyLimit {
		writeAdapterError(w, http.StatusRequestEntityTooLarge, "request_too_large", "request body exceeds 8 KiB")
		return nil, false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var body map[string]json.RawMessage
	if err := dec.Decode(&body); err != nil || body == nil {
		writeAdapterError(w, http.StatusBadRequest, "invalid_request_error", "request body must be a JSON object")
		return nil, false
	}
	var trailing json.RawMessage
	if err := dec.Decode(&trailing); err != io.EOF {
		writeAdapterError(w, http.StatusBadRequest, "invalid_request_error", "request body must contain a single JSON object")
		return nil, false
	}
	return body, true
}

func adapterRawNull(raw json.RawMessage) bool {
	return strings.TrimSpace(string(raw)) == "null"
}

// adapterRawString 严格取字符串：数字/布尔/数组一律失败，不做宽松转换。
func adapterRawString(raw json.RawMessage) (string, bool) {
	if adapterRawNull(raw) {
		return "", false
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", false
	}
	return s, true
}

// adapterRawInt 严格取整数：拒绝 5.0、5e0、"5"、true、null。
// 注意 json.Number 会把 JSON 字符串 "5" 也吃进去，所以必须先按字面量排除引号。
func adapterRawInt(raw json.RawMessage) (int, bool) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" || strings.HasPrefix(trimmed, `"`) {
		return 0, false
	}
	if !json.Valid(raw) {
		return 0, false
	}
	var num json.Number
	if err := json.Unmarshal(raw, &num); err != nil {
		return 0, false
	}
	text := num.String()
	if strings.ContainsAny(text, ".eE") {
		return 0, false
	}
	v, err := strconv.Atoi(text)
	if err != nil {
		return 0, false
	}
	return v, true
}

// adapterRawBool 严格取布尔：只有字面 true/false 合法。
func adapterRawBool(raw json.RawMessage) (bool, bool) {
	switch strings.TrimSpace(string(raw)) {
	case "true":
		return true, true
	case "false":
		return false, true
	}
	return false, false
}

// parseAdapterSearchRequest 逐字段校验；返回空 code 表示通过。
// 未知字段直接忽略（不进结构体即天然忽略，但已知字段拼错也不会被识别——
// 这是契约选择：未知字段必须可忽略）。
func parseAdapterSearchRequest(body map[string]json.RawMessage) (adapterSearchRequest, string, string) {
	req := adapterSearchRequest{count: searchAdapterDefaultCount}

	rawQuery, ok := body["query"]
	if !ok {
		return req, "invalid_request_error", "'query' is required"
	}
	query, ok := adapterRawString(rawQuery)
	if !ok {
		return req, "invalid_request_error", "'query' must be a string"
	}
	if strings.TrimSpace(query) == "" {
		return req, "invalid_request_error", "'query' must not be empty"
	}
	runes := utf8.RuneCountInString(query)
	if runes > searchAdapterMaxQuery {
		return req, "invalid_request_error", "'query' must be at most 128 characters"
	}
	// 契约允许 1 个字符；WorkBuddy 上游 schema 要求 >=2，提前拦截可避免
	// 「合法请求被上游 4xx 拒掉再映射成 500」的错误归因（见能力清单已知限制）。
	if runes < 2 {
		return req, "invalid_request_error", "'query' must be at least 2 characters"
	}
	req.query = query

	if raw, ok := body["count"]; ok {
		n, ok := adapterRawInt(raw)
		if !ok {
			return req, "invalid_request_error", "'count' must be an integer"
		}
		if n < searchAdapterMinCount || n > searchAdapterMaxCount {
			return req, "invalid_request_error", "'count' must be between 1 and 50"
		}
		req.count = n
	}

	if raw, ok := body["need_content"]; ok {
		b, ok := adapterRawBool(raw)
		if !ok {
			return req, "invalid_request_error", "'need_content' must be a boolean"
		}
		req.needContent = b
	}

	if raw, ok := body["ori_question"]; ok && !adapterRawNull(raw) {
		s, ok := adapterRawString(raw)
		if !ok {
			return req, "invalid_request_error", "'ori_question' must be a string or null"
		}
		if n := utf8.RuneCountInString(s); n == 0 || n > searchAdapterMaxQuery {
			return req, "invalid_request_error", "'ori_question' must be between 1 and 128 characters"
		}
		req.oriQuestion = s
	}

	if raw, ok := body["localization"]; ok {
		if adapterRawNull(raw) {
			// 契约 §2：localization 是 string，null 必须拒绝。
			return req, "invalid_request_error", "'localization' must be a string"
		}
		s, ok := adapterRawString(raw)
		if !ok {
			return req, "invalid_request_error", "'localization' must be a string"
		}
		req.localization = s
	}

	return req, "", ""
}

// adapterQueryOps 从查询文本里识别契约运算符。只做「是否出现」的判定，
// 不改写查询：WorkBuddy 上游没有结构化的域/语言/日期参数，运算符原样透传，
// 语义不保证，因此统一按 forwarded 报码（不冒充 native/structured）。
type adapterQueryOps struct {
	site        []string
	excludeSite []string
	lang        []string
	after       []string
	before      []string
}

func parseAdapterQueryOps(raw string) adapterQueryOps {
	var ops adapterQueryOps
	for _, tok := range splitAdapterTokens(raw) {
		if strings.HasPrefix(tok, `"`) {
			continue // 引号短语里的 site: 不是运算符
		}
		lower := strings.ToLower(tok)
		switch {
		case strings.HasPrefix(lower, "-site:") && len(tok) > 6:
			ops.excludeSite = append(ops.excludeSite, tok[6:])
		case strings.HasPrefix(lower, "site:") && len(tok) > 5:
			ops.site = append(ops.site, tok[5:])
		case strings.HasPrefix(lower, "lang:") && len(tok) > 5:
			ops.lang = append(ops.lang, tok[5:])
		case strings.HasPrefix(lower, "after:") && len(tok) > 6:
			ops.after = append(ops.after, tok[6:])
		case strings.HasPrefix(lower, "before:") && len(tok) > 7:
			ops.before = append(ops.before, tok[7:])
		}
	}
	return ops
}

// splitAdapterTokens 按空白切分，但尊重双引号（引号内的空白不切）。
func splitAdapterTokens(s string) []string {
	var toks []string
	var cur strings.Builder
	inQuote := false
	for _, r := range s {
		switch {
		case r == '"':
			inQuote = !inQuote
			cur.WriteRune(r)
		case unicode.IsSpace(r) && !inQuote:
			if cur.Len() > 0 {
				toks = append(toks, cur.String())
				cur.Reset()
			}
		default:
			cur.WriteRune(r)
		}
	}
	if cur.Len() > 0 {
		toks = append(toks, cur.String())
	}
	return toks
}

// adapterParseDate 只接受 YYYY 与 YYYY-MM-DD（契约里的两种日期精度）。
func adapterParseDate(s string) (time.Time, bool) {
	for _, layout := range []string{"2006-01-02", "2006"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// adapterRangeEmpty 判断 after/before 是否构成空区间。
// 运算符虽然只是 forwarded，但「after 晚于 before」在任何实现下都不可能
// 有结果，直接短路可避免无意义的上游调用与费用。
func adapterRangeEmpty(afters, befores []string) bool {
	if len(afters) == 0 || len(befores) == 0 {
		return false
	}
	var maxAfter time.Time
	for _, a := range afters {
		if t, ok := adapterParseDate(a); ok && t.After(maxAfter) {
			maxAfter = t
		}
	}
	if maxAfter.IsZero() {
		return false
	}
	minBefore := time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)
	found := false
	for _, b := range befores {
		if t, ok := adapterParseDate(b); ok {
			found = true
			if t.Before(minBefore) {
				minBefore = t
			}
		}
	}
	if !found {
		return false
	}
	return !maxAfter.Before(minBefore)
}

// adapterDedupKey 契约 §8 的去重键：scheme/host 小写、host 去尾点、
// path 去尾斜杠（根路径除外）、丢 fragment、丢 utm_*/gclid/fbclid、其余参数排序。
func adapterDedupKey(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if host == "" {
		return ""
	}
	if port := u.Port(); port != "" {
		host = net.JoinHostPort(host, port)
	}
	path := u.Path
	if path == "" {
		path = "/"
	}
	if len(path) > 1 {
		path = strings.TrimSuffix(path, "/")
	}
	q := u.Query()
	for k := range q {
		lk := strings.ToLower(k)
		if strings.HasPrefix(lk, "utm_") || lk == "gclid" || lk == "fbclid" {
			delete(q, k)
		}
	}
	key := strings.ToLower(u.Scheme) + "://" + host + path
	if enc := q.Encode(); enc != "" {
		key += "?" + enc
	}
	return key
}

func adapterStrPtr(s string) *string {
	if s == "" {
		return nil
	}
	v := s
	return &v
}

// adapterSnippetMax snippet 的目标长度（契约惯例 100–200；超出时按句子边界截断）。
const adapterSnippetMax = 200

// splitAdapterSnippet 把上游的长摘录拆成「UI 短摘要 + 模型长摘要」。
//
// 上游 /agenttool/v1/search 只给一个 snippet 字段，实测 700–1024 字，既不是契约
// 要求的 100–200 字短摘要，也不是空。此前整段塞进 snippet、summary 再复制一遍，
// 导致每条结果都报 summary_fallback——那是把「字段长度不合惯例」误报成「能力缺失」。
// 现在：summary 用上游原文（它本身就是逐结果的摘录），snippet 按句子边界截到 200 字内。
func splitAdapterSnippet(text string) (snippet, summary string) {
	summary = text
	runes := []rune(strings.TrimSpace(text))
	if len(runes) <= adapterSnippetMax {
		return string(runes), summary
	}
	// 预留 1 个字符给省略号；优先回退到 [120,199] 内的句末标点，避免半句截断。
	limit := adapterSnippetMax - 1
	cut := limit
	cutAtPunct := false
	for i := limit; i >= 120; i-- {
		switch runes[i-1] {
		case '。', '！', '？', '.', '!', '?', '；', ';', '\n':
			cut = i
			cutAtPunct = true
		}
		if cutAtPunct {
			break
		}
	}
	snippet = strings.TrimSpace(string(runes[:cut]))
	if !cutAtPunct {
		snippet += "…"
	}
	return snippet, summary
}

// normalizeAdapterResults 保持上游顺序去重后截断到 count；不给任何字段编造值。
func normalizeAdapterResults(out *upstream.SearchOutcome, count int) []adapterSearchResult {
	items := make([]adapterSearchResult, 0, count)
	if out == nil {
		return items
	}
	seen := map[string]bool{}
	for _, r := range out.Results {
		key := adapterDedupKey(r.URL)
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		snippet, summary := splitAdapterSnippet(r.Snippet)
		items = append(items, adapterSearchResult{
			RerankScore: 0, // 上游无相关性分数：0 同时表示未知与最低
			Title:       r.Title,
			URL:         r.URL,
			Snippet:     snippet,
			Summary:     summary, // 上游长摘录原文，不再复制 snippet
			Content:     "",
			SiteName:    adapterStrPtr(r.Site),
			SiteIcon:    adapterStrPtr(r.Favicon),
			Date:        nil, // 上游无发布时间
			Authority:   -1,  // 上游无权威层级
		})
		if len(items) >= count {
			break
		}
	}
	return items
}

// adapterBackfill 为 need_content=true 的结果补正文：逐条有界抓取，
// 单页 1 MiB、总量 2 MiB、总预算与检索共用。失败/超时不拖垮整个响应，
// 只把该条 content 留空并报 content_unavailable。
func (h *Handler) adapterBackfill(ctx context.Context, meta upstream.ChatMeta, items []adapterSearchResult, deadline time.Time) map[string]bool {
	codes := map[string]bool{}
	total := 0
	truncated := false
	for i := range items {
		if truncated {
			continue
		}
		remaining := time.Until(deadline) - 500*time.Millisecond
		if remaining <= 0 {
			codes["content_unavailable"] = true
			break
		}
		per := remaining
		if per > searchAdapterPageBudget {
			per = searchAdapterPageBudget
		}
		fctx, cancel := context.WithTimeout(ctx, per)
		fo, fail := h.runFetch(fctx, meta, items[i].URL, "")
		cancel()
		if fail != nil || fo == nil || strings.TrimSpace(fo.Content) == "" {
			codes["content_unavailable"] = true
			continue
		}
		content := fo.Content
		if len(content) > searchAdapterPageMaxBytes {
			codes["content_unavailable"] = true
			continue
		}
		if total+len(content) > searchAdapterResponseMaxBytes {
			// 从末位开始裁剪：当前条及其后不再补正文。
			codes["content_truncated"] = true
			truncated = true
			continue
		}
		items[i].Content = content
		total += len(content)
		if items[i].Title == "" && fo.Title != "" {
			items[i].Title = fo.Title
		}
	}
	return codes
}

// writeAdapterFailure 把上游失败映射成契约里的稳定 code。
// 关键裁决：上游 401/403 绝不映射为北向 401/403（那是部署方配置问题），
// 一律 500 upstream_authentication_error，避免调用方误判自己的密钥失效。
func (h *Handler) writeAdapterFailure(w http.ResponseWriter, fail *searchFailure, op string) {
	status, code, msg := mapAdapterFailure(fail, op)
	if status == http.StatusTooManyRequests && fail.retryAfter > 0 {
		secs := int(fail.retryAfter / time.Second)
		if secs < 1 {
			secs = 1
		}
		if secs > 300 {
			secs = 300
		}
		w.Header().Set("Retry-After", strconv.Itoa(secs))
	}
	writeAdapterError(w, status, code, msg)
}

// adapterTotalBudgetExhausted 判定失败是否由「整个请求的总预算」耗尽引起。
//
// 只有父 ctx 已到期才算总预算耗尽；子 ctx（单次调用 20s）到期时父 ctx 仍活着，
// 那是 upstream_timeout。两者在 HTTP 上都是 504，但 code 不同，监控据此区分
// 「上游变慢」与「请求太重/补全太多」。
func adapterTotalBudgetExhausted(fail *searchFailure, ctx context.Context) bool {
	if fail == nil {
		return false
	}
	if !errors.Is(fail.err, context.DeadlineExceeded) && !os.IsTimeout(fail.err) {
		return false
	}
	return errors.Is(ctx.Err(), context.DeadlineExceeded)
}

func mapAdapterFailure(fail *searchFailure, op string) (int, string, string) {
	if fail == nil {
		return http.StatusInternalServerError, "upstream_service_error", op + " upstream is temporarily unavailable"
	}
	if fail.emptyContent {
		return http.StatusNotFound, "fetch_no_content", "the target page has no extractable content"
	}
	if fail.err != nil && (errors.Is(fail.err, context.DeadlineExceeded) || os.IsTimeout(fail.err)) {
		return http.StatusGatewayTimeout, "upstream_timeout", op + " upstream timed out"
	}
	// 畸形响应（2xx 但 body 不是合法信封）：上游实现问题，不是链路问题。
	// 必须与连接层失败分开，否则运维会去查网络（wire-contract §6.2）。
	if errors.Is(fail.err, upstream.ErrMalformedResponse) {
		return http.StatusInternalServerError, "upstream_invalid_response", op + " upstream returned an invalid response"
	}
	// 上游 401/403：部署方凭据/权限问题。Classify 对裸 401 会落到 ErrClient，
	// 若只按 Kind 映射会被误报成「请求被拒」，故先按状态码收口。
	if fail.status == http.StatusUnauthorized || fail.status == http.StatusForbidden {
		return http.StatusInternalServerError, "upstream_authentication_error", op + " upstream authentication failed"
	}
	// Fetch 的目标侧错误有独立码（wire-contract §6.2）：目标 404 与连接失败都
	// 属于「这一页取不到」，不是上游服务故障。Search 没有这层语义，不套用。
	if op == "fetch" {
		if fail.status == http.StatusNotFound || fail.kind == upstream.ErrNotFound {
			return http.StatusNotFound, "fetch_not_found", "the target page was not found"
		}
	}
	switch fail.kind {
	case upstream.ErrSoftRate:
		return http.StatusTooManyRequests, "upstream_rate_limit", op + " upstream rate limited the request"
	case upstream.ErrHardCredit:
		return http.StatusInternalServerError, "upstream_billing_error", op + " upstream rejected the request due to billing"
	case upstream.ErrSessionDead, upstream.ErrAccountFault, upstream.ErrChannelRefused, upstream.ErrWafBlock:
		return http.StatusInternalServerError, "upstream_authentication_error", op + " upstream authentication failed"
	case upstream.ErrServer, upstream.ErrUpstreamBusy:
		return http.StatusInternalServerError, "upstream_service_error", op + " upstream is temporarily unavailable"
	case upstream.ErrEgress:
		return http.StatusInternalServerError, "upstream_network_error", op + " upstream connection failed"
	case upstream.ErrContentBlocked:
		return http.StatusBadRequest, "invalid_request_error", "request blocked by upstream content policy"
	case upstream.ErrNone:
		if fail.err != nil {
			if op == "fetch" {
				// DNS 失败 / 连接被拒 / 读体中断：契约把 Fetch 的连接层失败归到
				// 404 fetch_unavailable（可重试），与「上游服务挂了」区分开。
				return http.StatusNotFound, "fetch_unavailable", "the target page could not be retrieved"
			}
			return http.StatusInternalServerError, "upstream_network_error", op + " upstream connection failed"
		}
		return http.StatusInternalServerError, "upstream_service_error", "no upstream account is currently available"
	default:
		return http.StatusInternalServerError, "upstream_request_rejected", op + " upstream rejected the request"
	}
}

// searchToolsSearch 处理 POST /v1/tools/search。
func (h *Handler) searchToolsSearch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		writeAdapterError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method not allowed")
		return
	}
	body, ok := readAdapterBody(w, r)
	if !ok {
		return
	}
	req, code, msg := parseAdapterSearchRequest(body)
	if code != "" {
		writeAdapterError(w, http.StatusBadRequest, code, msg)
		return
	}

	start := time.Now()
	codes := map[string]bool{}
	if req.count > upstream.SearchMaxResultsCap {
		codes["count_limited"] = true
	}
	ops := parseAdapterQueryOps(req.query)
	if len(ops.site) > 0 {
		codes["site_forwarded"] = true
	}
	if len(ops.excludeSite) > 0 {
		codes["exclude_site_forwarded"] = true
	}
	if len(ops.lang) > 0 {
		codes["lang_forwarded"] = true
	}
	if len(ops.after) > 0 {
		codes["after_forwarded"] = true
	}
	if len(ops.before) > 0 {
		codes["before_forwarded"] = true
	}
	if req.oriQuestion != "" {
		codes["ori_question_ignored"] = true
	}
	if req.localization != "" {
		// 上游没有 IP 本地化参数；是 IP 还是乱码都不影响结论，一律忽略并报码。
		codes["localization_ignored"] = true
	}

	// 空区间直接返回空结果：不产生上游费用，也不返回越界结果。
	if adapterRangeEmpty(ops.after, ops.before) {
		setAdapterDegraded(w, codes)
		writeJSON(w, http.StatusOK, map[string]any{"results": []adapterSearchResult{}})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), searchAdapterTotalBudget)
	defer cancel()
	meta := searchMetaFromRequest(r)
	maxResults := req.count
	if maxResults > upstream.SearchMaxResultsCap {
		maxResults = upstream.SearchMaxResultsCap
	}
	// 检索单独限 20s：单次调用超时与总预算耗尽必须是两个码。
	callCtx, callCancel := context.WithTimeout(ctx, searchAdapterCallBudget)
	out, fail := h.runSearch(callCtx, req.query, maxResults, meta)
	callCancel()
	if fail != nil {
		// 超时归因：父 ctx（30s）已到期 = 整个请求没预算了（deadline_exceeded）；
		// 只有子 ctx（20s）到期 = 这一次上游调用慢（upstream_timeout）。
		if adapterTotalBudgetExhausted(fail, ctx) {
			writeAdapterError(w, http.StatusGatewayTimeout, "deadline_exceeded", "the request exceeded the total time budget")
			return
		}
		h.writeAdapterFailure(w, fail, "search")
		return
	}

	items := normalizeAdapterResults(out, req.count)
	if req.needContent {
		for c := range h.adapterBackfill(ctx, meta, items, start.Add(searchAdapterTotalBudget)) {
			codes[c] = true
		}
	}

	setAdapterDegraded(w, codes)
	writeJSON(w, http.StatusOK, map[string]any{"results": items})
}

// validateAdapterFetchURL 北向 URL 校验：长度按码位、禁 userinfo/控制字符、
// 只允许 http(s) 与 80/443 端口、字面私网地址直接 403。
// 说明：DNS 解析与重定向逐跳校验由上游服务端负责（它有自己的 isPrivateIP），
// 本层不做 DNS（避免 TOCTOU 假安全），只拦字面量。
func validateAdapterFetchURL(raw string) (string, int, string, string) {
	target := strings.TrimSpace(raw)
	if target == "" {
		return "", http.StatusBadRequest, "invalid_request_error", "'url' is required"
	}
	if utf8.RuneCountInString(target) > searchAdapterMaxURLRunes {
		return "", http.StatusBadRequest, "invalid_request_error", "'url' must be at most 8192 characters"
	}
	for _, r := range target {
		if r < 0x20 || r == 0x7f {
			return "", http.StatusBadRequest, "invalid_request_error", "'url' must not contain control characters"
		}
	}
	u, err := url.Parse(target)
	if err != nil {
		return "", http.StatusBadRequest, "invalid_request_error", "'url' is not a valid URL"
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", http.StatusBadRequest, "invalid_request_error", "'url' must use http or https"
	}
	if u.Host == "" || u.Hostname() == "" {
		return "", http.StatusBadRequest, "invalid_request_error", "'url' must have a host"
	}
	if u.User != nil {
		return "", http.StatusBadRequest, "invalid_request_error", "'url' must not contain credentials"
	}
	if port := u.Port(); port != "" && port != "80" && port != "443" {
		return "", http.StatusForbidden, "fetch_forbidden", "fetch to this port is not allowed"
	}
	if ip := net.ParseIP(u.Hostname()); ip != nil {
		if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() ||
			ip.IsUnspecified() || ip.IsMulticast() {
			return "", http.StatusForbidden, "fetch_private_address", "fetch to a private address is not allowed"
		}
	}
	return target, 0, "", ""
}

// adapterTitleFromContent 取正文的前置一级标题：只在开头 20 个非空行内找 `# `，
// 避免把正文中间的小节标题误当文档标题。
func adapterTitleFromContent(content string) string {
	seen := 0
	for _, line := range strings.Split(content, "\n") {
		t := strings.TrimSpace(line)
		if t == "" {
			continue
		}
		if seen++; seen > 20 {
			break
		}
		if strings.HasPrefix(t, "# ") {
			h := strings.TrimSpace(strings.TrimPrefix(t, "# "))
			if h != "" && utf8.RuneCountInString(h) <= 200 {
				return h
			}
		}
	}
	return ""
}

// pickAdapterTitle 选择抓取结果的标题。
//
// 上游 webfetch 有时把**站点名**当标题（公众号文章实测返回「微信公众平台」，
// 真正标题在正文的 `# ...` 里）。策略：
//   - 上游标题为空 → 用正文首个 H1；
//   - 上游标题是短站点名（≤8 字）且正文 H1 更长 → 用 H1；
//   - 其余情况保留上游标题，避免把正文小标题或栏目名当标题。
//
// H1 来自页面自身，不是编造；无法判定时宁可保留上游原值。
func pickAdapterTitle(title, content string) string {
	h1 := adapterTitleFromContent(content)
	title = strings.TrimSpace(title)
	if h1 == "" || title == h1 {
		return title
	}
	if title == "" {
		return h1
	}
	if utf8.RuneCountInString(title) <= 8 && utf8.RuneCountInString(h1) > utf8.RuneCountInString(title) {
		return h1
	}
	return title
}

// searchToolsFetch 处理 POST /v1/tools/fetch。
func (h *Handler) searchToolsFetch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		writeAdapterError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method not allowed")
		return
	}
	body, ok := readAdapterBody(w, r)
	if !ok {
		return
	}
	rawURL, ok := body["url"]
	if !ok {
		writeAdapterError(w, http.StatusBadRequest, "invalid_request_error", "'url' is required")
		return
	}
	target, status, code, msg := validateAdapterFetchURLRaw(rawURL)
	if status != 0 {
		writeAdapterError(w, status, code, msg)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), searchAdapterTotalBudget)
	defer cancel()
	out, fail := h.runFetch(ctx, searchMetaFromRequest(r), target, "")
	if fail != nil {
		h.writeAdapterFailure(w, fail, "fetch")
		return
	}
	if out == nil || strings.TrimSpace(out.Content) == "" {
		writeAdapterError(w, http.StatusNotFound, "fetch_no_content", "the target page has no extractable content")
		return
	}
	// 单页正文上限：契约要求超限返回 404 fetch_content_too_large，不得截断后
	// 冒充完整正文，也不得 200 空页。
	if len(out.Content) > searchAdapterPageMaxBytes {
		writeAdapterError(w, http.StatusNotFound, "fetch_content_too_large", "the page content exceeds the 1 MiB limit")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"title":   pickAdapterTitle(out.Title, out.Content),
		"content": out.Content,
	})
}

// validateAdapterFetchURLRaw 先做严格类型判定，再交给值校验。
func validateAdapterFetchURLRaw(raw json.RawMessage) (string, int, string, string) {
	if adapterRawNull(raw) {
		return "", http.StatusBadRequest, "invalid_request_error", "'url' must be a string"
	}
	s, ok := adapterRawString(raw)
	if !ok {
		return "", http.StatusBadRequest, "invalid_request_error", "'url' must be a string"
	}
	return validateAdapterFetchURL(s)
}

// searchToolsNotFound /v1/tools 前缀下的未知路径：返回契约错误体而不是
// net/http 的纯文本 404，也不做任何 3xx 重定向（部分客户端会改写方法）。
func (h *Handler) searchToolsNotFound(w http.ResponseWriter, r *http.Request) {
	h.setSearchAdapterHeaders(w, r)
	writeAdapterError(w, http.StatusNotFound, "invalid_request_error", "unknown path")
}
