// images_async.go 图像后处理（异步）端点：/v2/async/images/edits + /v2/async/images/tasks。
//
// 上游契约（对齐官方客户端内置技能 buddy-image-processing，实测 2026-11-27）：
//   - 提交 POST {webBase}/v2/async/images/edits
//     body {model, response_format:"url", image:[<base64>] 或 image_url:[<url>], prompt?}
//     返回统一信封 {code,msg,requestId,data:{id,status:"queued",created_at}}
//   - 轮询 POST {webBase}/v2/async/images/tasks
//     body {task_id}
//     返回 {code,msg,data:{id,status:queued|in_progress|completed|failed,
//     data:[{url}], usage:{credit}, error:{message}}}
//
// 与同步图像的区别：这条链路的模型是 vod-* 图像处理（擦除/修复/增强/美颜/抠图），
// 按次计费；结果走 task 轮询，URL 在 vod-qcloud 上只有 10 分钟有效期。
//
// 任务按账号隔离：查询必须用提交时的同一个号，由 handler 内存映射保证。
package upstream

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/linguo2625469/workbuddy2api-panel/internal/auth"
)

const (
	// asyncImageSubmitPath 异步图像处理提交端点。注意是 /edits 后缀：
	// 直接 POST /v2/async/images 会 404（官方技能脚本的 _endpoint_url 会补该后缀）。
	asyncImageSubmitPath = "/v2/async/images/edits"
	// asyncImageTaskPath 异步图像处理轮询端点。
	asyncImageTaskPath = "/v2/async/images/tasks"

	// asyncImageTimeout 单次提交/轮询的上限。提交实测 <1s，轮询 <1s；
	// 处理时长在任务侧（实测 1024×1024 抠图 53s），不占这里。
	asyncImageTimeout = 30 * time.Second

	// AsyncImageMaxResponseBytes 单次响应上限（轮询只回 URL，1MB 足够）。
	AsyncImageMaxResponseBytes = 1 << 20
)

// AsyncImageTask 一次异步图像处理任务的状态。
type AsyncImageTask struct {
	TaskID      string
	Status      string // queued | in_progress | completed | failed
	CreatedAt   int64
	CompletedAt int64
	Items       []ImageItem
	Credit      float64
	HasCredit   bool
	RequestID   string
	ErrMessage  string
}

// asyncImageHeaders 异步图像请求头。
//
// 只带官方技能脚本实际发送的三项（Authorization / Content-Type / X-User-Id）：
// 这条链路官方是 Python 技能直连，没有桌面端 chat 的整套指纹头；多塞头反而
// 让同一账号出现第二种客户端指纹。
func (c *Client) asyncImageHeaders(req *http.Request, a *auth.Auth) {
	req.Header.Set("Authorization", "Bearer "+a.AccessTokenValue())
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if a != nil && a.UID != "" {
		req.Header.Set("X-User-Id", a.UID)
	}
}

// asyncImageEnvelope 上游统一信封（提交与轮询同构）。
type asyncImageEnvelope struct {
	Code      int    `json:"code"`
	Msg       string `json:"msg"`
	RequestID string `json:"requestId"`
	Data      struct {
		ID          string      `json:"id"`
		Status      string      `json:"status"`
		CreatedAt   int64       `json:"created_at"`
		CompletedAt int64       `json:"completed_at"`
		Data        []ImageItem `json:"data"`
		Usage       struct {
			Credit float64 `json:"credit"`
		} `json:"usage"`
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	} `json:"data"`
}

// SubmitAsyncImage 提交一次异步图像处理任务。
//
// body 由 handler 按上游字段白名单构造（model / image / image_url / prompt），
// 这里只负责编码 + 一次调用 + 信封解析，不做选号与重试。
func (c *Client) SubmitAsyncImage(ctx context.Context, a *auth.Auth, body map[string]any) (*AsyncImageTask, error) {
	return c.callAsyncImage(ctx, a, asyncImageSubmitPath, body)
}

// QueryAsyncImage 查询一次异步图像处理任务。
func (c *Client) QueryAsyncImage(ctx context.Context, a *auth.Auth, taskID string) (*AsyncImageTask, error) {
	return c.callAsyncImage(ctx, a, asyncImageTaskPath, map[string]any{"task_id": taskID})
}

func (c *Client) callAsyncImage(ctx context.Context, a *auth.Auth, path string, body map[string]any) (*AsyncImageTask, error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("marshal async image payload: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, asyncImageTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.webBase(a)+path, bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	c.asyncImageHeaders(req, a)

	binding := c.bindFor(a)
	_, _, hc := c.clientTripleForBinding(binding)
	resp, err := hc.Do(req)
	if err != nil {
		c.noteEgressResult(binding, false)
		if isEgressError(err) {
			return nil, &Error{Kind: ErrEgress, Msg: "egress: " + err.Error()}
		}
		return nil, err
	}
	c.noteEgressResult(binding, true)
	defer resp.Body.Close()

	rawResp, err := io.ReadAll(io.LimitReader(resp.Body, AsyncImageMaxResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read async image response: %w", err)
	}
	if len(rawResp) > AsyncImageMaxResponseBytes {
		return nil, &Error{Kind: ErrServer, Status: resp.StatusCode, Msg: "async image response too large"}
	}

	if resp.StatusCode >= 400 {
		kind := Classify(resp.StatusCode, string(rawResp))
		e := &Error{Kind: kind, Status: resp.StatusCode, Msg: truncate(string(rawResp), 300)}
		if d, ok := ParseRetryAfter(resp.Header); ok {
			e.RetryAfter = d
		}
		return nil, e
	}

	var env asyncImageEnvelope
	if err := json.Unmarshal(rawResp, &env); err != nil {
		return nil, fmt.Errorf("parse async image response: %w (body: %s)", err, truncate(string(rawResp), 200))
	}
	if env.Code != 0 {
		// 200 + 业务码：与同步图像同口径先让 Classify 认余额/限流，再兜底 ErrClient。
		kind := Classify(resp.StatusCode, string(rawResp))
		if kind == ErrNone {
			switch {
			case IsModelRateLimit(string(rawResp)):
				kind = ErrSoftRate
			default:
				kind = ErrClient
			}
		}
		return nil, &Error{Kind: kind, Status: resp.StatusCode, Code: env.Code,
			Msg: fmt.Sprintf("code=%d msg=%s", env.Code, truncate(env.Msg, 200))}
	}

	out := &AsyncImageTask{
		TaskID:      env.Data.ID,
		Status:      env.Data.Status,
		CreatedAt:   env.Data.CreatedAt,
		CompletedAt: env.Data.CompletedAt,
		Items:       env.Data.Data,
		Credit:      env.Data.Usage.Credit,
		HasCredit:   env.Data.Usage.Credit > 0,
		RequestID:   env.RequestID,
		ErrMessage:  env.Data.Error.Message,
	}
	if out.TaskID == "" {
		out.TaskID = env.Data.ID
	}
	if out.Status == "" && len(out.Items) > 0 {
		// 上游缺 status 但有产物：按成功处理（与北向「产物优先于 error」同口径）。
		out.Status = "completed"
	}
	return out, nil
}
