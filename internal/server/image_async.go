// image_async.go 图像后处理（异步）北向适配面：
//
//	POST /async/v1/images/generations            创建任务
//	GET  /async/v1/images/generations/{task_id}  轮询任务
//
// 契约来源：image-adapter 技能的异步投影（同步 /v1/images/generations 的同构形态）。
// 请求体与同步一致（prompt / image / model / ...），区别只有三点：
//   - 创建回 202 + 只含 task_id；
//   - 结果分两次拿，终态判定看 status（succeeded / failure），不看 HTTP 状态；
//   - 失败也是 200 + status:failure，不能 4xx（否则客户端会永远重试一个不会变的任务）。
//
// 与同步图像前门的分工：/v1/images/generations 走 hunyuan-image-* 生成；本文件走
// vod-* 图像后处理（erase / restore / enhance-fidelity / portrait-beauty / matting），
// 上游是 /v2/async/images/edits + /v2/async/images/tasks。
//
// 三处登记过的偏差（均在 search-adapter/image-async 文档里写明）：
//  1. model 必填：没有可声明的渠道默认值，宁可 400 也不替调用方选一个收费动作。
//  2. 异步只交付 URL：response_format 无条件改写为 url，b64_json 不报错；终态
//     若上游只回 b64，判 failure(carrier_unavailable)，任务行不存图片字节。
//  3. 上游 401/403/5xx 一律 502 InternalServiceError，不回显上游报文。
package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/linguo2625469/workbuddy2api-panel/internal/auth"
	"github.com/linguo2625469/workbuddy2api-panel/internal/upstream"
)

const (
	// imageAsyncTaskTTL 任务映射保留时长。上游结果 URL 只有 10 分钟有效期，
	// 但任务本身与状态可查更久；2h 与视频任务同口径，够客户端轮询与补查。
	imageAsyncTaskTTL = 2 * time.Hour

	// imageAsyncToolLabel 请求日志「模型」列的兜底标识（解析出 model 后覆盖）。
	imageAsyncToolLabel = "WorkBuddy图片后处理"

	imageAsyncObject = "image.generation.task"
)

// imageAsyncTaskEntry 一次异步图像处理任务的登记项。
type imageAsyncTaskEntry struct {
	acct    *auth.Auth
	model   string
	created time.Time
	// recorded 积分只记一次：客户端会反复轮询，重复记账会放大用量统计。
	recorded bool
}

func (h *Handler) rememberImageAsyncTask(taskID string, acct *auth.Auth, model string) {
	if taskID == "" || acct == nil {
		return
	}
	h.imageAsyncMu.Lock()
	defer h.imageAsyncMu.Unlock()
	if h.imageAsyncTasks == nil {
		h.imageAsyncTasks = make(map[string]*imageAsyncTaskEntry)
	}
	now := time.Now()
	for id, e := range h.imageAsyncTasks {
		if now.Sub(e.created) > imageAsyncTaskTTL {
			delete(h.imageAsyncTasks, id)
		}
	}
	h.imageAsyncTasks[taskID] = &imageAsyncTaskEntry{acct: acct, model: model, created: now}
}

func (h *Handler) lookupImageAsyncTask(taskID string) (*imageAsyncTaskEntry, bool) {
	h.imageAsyncMu.Lock()
	defer h.imageAsyncMu.Unlock()
	e, ok := h.imageAsyncTasks[taskID]
	if !ok {
		return nil, false
	}
	if time.Since(e.created) > imageAsyncTaskTTL {
		delete(h.imageAsyncTasks, taskID)
		return nil, false
	}
	return e, true
}

// writeArkError 方舟信封：只有 code 与 message 两个键（不套 OpenAI 的 type/param）。
func writeArkError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]any{"code": code, "message": msg},
	})
}

// imageAsyncFailure 把上游失败收敛成方舟码表里的稳定码。
// 关键归因：上游 401/403/5xx 是渠道侧问题，一律 502，不能告诉客户端「你写错了」。
func imageAsyncFailure(fail *searchFailure) (status int, code, msg string) {
	if fail == nil {
		return http.StatusBadGateway, "InternalServiceError", "upstream is temporarily unavailable"
	}
	if fail.err != nil && (errors.Is(fail.err, context.DeadlineExceeded) || os.IsTimeout(fail.err)) {
		return http.StatusGatewayTimeout, "RequestTimeout", "upstream request timed out"
	}
	if fail.status == http.StatusUnauthorized || fail.status == http.StatusForbidden {
		return http.StatusBadGateway, "InternalServiceError", "channel authentication failed"
	}
	switch fail.kind {
	case upstream.ErrSoftRate, upstream.ErrHardCredit:
		return http.StatusTooManyRequests, "AccountRateLimitExceeded", "upstream quota or rate limit exceeded"
	case upstream.ErrServer, upstream.ErrUpstreamBusy, upstream.ErrEgress:
		return http.StatusBadGateway, "InternalServiceError", "upstream service error"
	case upstream.ErrSessionDead, upstream.ErrAccountFault, upstream.ErrChannelRefused, upstream.ErrWafBlock:
		return http.StatusBadGateway, "InternalServiceError", "channel authentication failed"
	case upstream.ErrClient:
		return http.StatusBadRequest, "InvalidParameter", "request rejected by upstream: check model, image and prompt"
	case upstream.ErrNone:
		return http.StatusBadGateway, "InternalServiceError", "no upstream account is currently available"
	default:
		return http.StatusBadGateway, "InternalServiceError", "upstream service error"
	}
}

// asyncImageCreate 处理 POST /async/v1/images/generations。
func (h *Handler) asyncImageCreate(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, imageMaxRequestBytes)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		writeArkError(w, http.StatusBadRequest, "InvalidParameter", "failed to read request body")
		return
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil || payload == nil {
		writeArkError(w, http.StatusBadRequest, "InvalidParameter", "request body must be a JSON object")
		return
	}

	model := strings.TrimSpace(stringField(payload["model"]))
	if model == "" {
		// 登记偏差：没有渠道级默认值，替调用方选一个收费动作不可接受。
		writeArkError(w, http.StatusBadRequest, "InvalidParameter", "model is required")
		return
	}
	// collectImageRefs 负责把 string / string[] / null 归一成非空字符串列表，
	// 空串与超长元素直接报错；同时删掉原字段，避免重复下发。
	refs, err := collectImageRefs(payload)
	if err != nil {
		writeArkError(w, http.StatusBadRequest, "InvalidParameter", err.Error())
		return
	}
	if len(refs) == 0 {
		writeArkError(w, http.StatusBadRequest, "InvalidParameter", "image is required for image post-processing")
		return
	}

	urls := make([]string, 0, len(refs))
	b64s := make([]string, 0, len(refs))
	for _, ref := range refs {
		if isHTTPRef(ref) {
			urls = append(urls, ref)
			continue
		}
		b64s = append(b64s, stripDataURI(ref))
	}
	if len(urls) > 0 && len(b64s) > 0 {
		// 混合载体上游没有定义：不猜、不下载，直接拒绝。
		writeArkError(w, http.StatusBadRequest, "InvalidParameter",
			"mixed image carriers are not supported: use all URLs or all base64")
		return
	}

	body := map[string]any{"model": model, "response_format": "url"} // 异步只交付 URL
	if len(urls) > 0 {
		body["image_url"] = urls
	} else {
		body["image"] = b64s
	}
	if p := strings.TrimSpace(stringField(payload["prompt"])); p != "" {
		body["prompt"] = p
	}

	var used *auth.Auth
	out, fail := rotateAgentTool(h, r.Context(), "image-async-submit",
		func(acct *auth.Auth) (*upstream.AsyncImageTask, error) {
			used = acct // 成功时即出票账号；查询必须用它
			return h.cfg.Upstream.SubmitAsyncImage(r.Context(), acct, body)
		})
	if fail != nil {
		status, code, msg := imageAsyncFailure(fail)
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
		writeArkError(w, status, code, msg)
		return
	}
	if out.TaskID == "" {
		writeArkError(w, http.StatusBadGateway, "InternalServiceError", "upstream returned no task id")
		return
	}
	h.rememberImageAsyncTask(out.TaskID, used, model)

	if tr := requestTraceFromContext(r.Context()); tr != nil {
		tr.model = model
	}
	w.Header().Set("X-WB2A-Image-Task", out.TaskID)
	if out.RequestID != "" {
		w.Header().Set("X-WB2A-Upstream-Request-Id", out.RequestID)
	}
	// 202 + 只有 task_id：id/status/created 属于轮询视图，提交时补齐等于泄漏内部形状。
	writeJSON(w, http.StatusAccepted, map[string]any{"task_id": out.TaskID})
}

// asyncImageTask 处理 GET /async/v1/images/generations/{task_id}。
func (h *Handler) asyncImageTask(w http.ResponseWriter, r *http.Request) {
	taskID := strings.TrimSpace(r.PathValue("task_id"))
	entry, ok := h.lookupImageAsyncTask(taskID)
	if !ok {
		writeArkError(w, http.StatusNotFound, "NotFound",
			"unknown image task (tasks are kept in memory for 2h and do not survive a restart)")
		return
	}
	acct := entry.acct
	if tr := requestTraceFromContext(r.Context()); tr != nil {
		tr.model = entry.model
	}
	if acct.NeedsRefresh(h.cfg.RefreshSkew) {
		if err := h.cfg.Upstream.RefreshToken(acct); err == nil {
			_ = acct.SaveAtomic()
		}
	}

	out, err := h.cfg.Upstream.QueryAsyncImage(r.Context(), acct, taskID)
	if err != nil {
		var ue *upstream.Error
		if errors.As(err, &ue) {
			h.applyErrorPolicy(acct.UID, ue.Kind, ue.Msg, "", ue)
		}
		fail := &searchFailure{status: 0, err: err}
		if errors.As(err, &ue) {
			fail.status, fail.kind = ue.Status, ue.Kind
			fail.retryAfter = ue.RetryAfter
		}
		status, code, msg := imageAsyncFailure(fail)
		if status == http.StatusTooManyRequests && fail.retryAfter > 0 {
			secs := int(fail.retryAfter / time.Second)
			if secs < 1 {
				secs = 1
			}
			w.Header().Set("Retry-After", strconv.Itoa(secs))
		}
		writeArkError(w, status, code, msg)
		return
	}

	created := entry.created.Unix()
	if out.CreatedAt > 0 {
		created = out.CreatedAt
	}
	returnedID := out.TaskID
	if returnedID == "" {
		returnedID = taskID
	}
	payload := map[string]any{
		"task_id": returnedID,
		"id":      returnedID, // 老客户端按 id 解析，保留同值别名
		"object":  imageAsyncObject,
		"created": created,
	}

	switch strings.ToLower(out.Status) {
	case "completed":
		url, bad := imageAsyncDeliverableURL(out)
		if url == "" {
			payload["status"] = "failure"
			payload["error"] = map[string]any{"code": bad, "message": "upstream returned no deliverable image URL"}
			writeJSON(w, http.StatusOK, payload)
			return
		}
		payload["status"] = "succeeded"
		payload["data"] = []map[string]any{{"url": url}}
		if out.HasCredit {
			payload["usage"] = map[string]any{"credit": out.Credit}
			h.imageAsyncMu.Lock()
			shouldRecord := !entry.recorded
			entry.recorded = true
			h.imageAsyncMu.Unlock()
			if shouldRecord {
				h.recordMediaUsage(acct, entry.model, out.Credit)
			}
		}
		if out.RequestID != "" {
			w.Header().Set("X-WB2A-Upstream-Request-Id", out.RequestID)
		}
		writeJSON(w, http.StatusOK, payload)
	case "failed":
		// 失败也是 200：4xx/5xx 会让客户端把「已失败的任务」当查询失败而无限重试。
		payload["status"] = "failure"
		payload["error"] = map[string]any{"code": "task_failed", "message": "image task failed upstream"}
		writeJSON(w, http.StatusOK, payload)
	case "in_progress":
		payload["status"] = "in_progress"
		writeJSON(w, http.StatusAccepted, payload)
	default:
		// queued 与未知状态都折叠成 queued（客户端只认四个词）。
		payload["status"] = "queued"
		writeJSON(w, http.StatusAccepted, payload)
	}
}

// imageAsyncDeliverableURL 只接受 http(s) URL 作为产物。
// 上游只回 b64 时返回空 + carrier_unavailable（任务行不存图片字节）。
func imageAsyncDeliverableURL(out *upstream.AsyncImageTask) (url, errCode string) {
	for _, item := range out.Items {
		if u := strings.TrimSpace(item.URL); u != "" {
			if strings.HasPrefix(strings.ToLower(u), "data:") {
				return "", "carrier_unavailable"
			}
			return u, ""
		}
	}
	for _, item := range out.Items {
		if strings.TrimSpace(item.B64JSON) != "" {
			return "", "carrier_unavailable"
		}
	}
	return "", "empty_result"
}

// isHTTPRef 判断参考图是否是公网 URL。
func isHTTPRef(ref string) bool {
	lower := strings.ToLower(ref)
	return strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://")
}

// stripDataURI 去掉 data URI 前缀，只留 base64（上游 image[] 只吃裸 base64）。
func stripDataURI(ref string) string {
	if !strings.HasPrefix(strings.ToLower(ref), "data:") {
		return ref
	}
	if comma := strings.IndexByte(ref, ','); comma >= 0 {
		return ref[comma+1:]
	}
	return ref
}
