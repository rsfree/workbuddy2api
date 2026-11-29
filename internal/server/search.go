// search.go 联网搜索的轮转内核。
//
// 定位：把上游 /agenttool/v1/search 的调用接进网关的账号池语义（选号 / 在途租约 /
// token 刷新 / 错误策略 / 轮转退避），与 chat 路径共享同一套账号健康语义——搜索
// 失败同样会按 Kind 冷却或熔断对应账号。
//
// 对外只暴露一个协议入口：POST /v1/search/messages（Anthropic Messages 兼容形态，
// 见 messages.go）。不再提供自创的 OpenAI 风格 /v1/search——OpenAI 没有该端点，
// 任何 OpenAI 系客户端都不会调用它，多一个入口只是多一份要维护的契约。
package server

import (
	"context"
	"errors"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/linguo2625469/workbuddy2api-panel/internal/auth"
	"github.com/linguo2625469/workbuddy2api-panel/internal/logfmt"
	"github.com/linguo2625469/workbuddy2api-panel/internal/session"
	"github.com/linguo2625469/workbuddy2api-panel/internal/upstream"
)

// searchToolLabel 搜索流量在请求日志「模型」列里的标识。
// 搜索不是模型调用，但该列留空会让面板无法区分这类流量与异常请求。
const searchToolLabel = "WorkBuddy搜索工具"

// searchFailure 轮转全部失败后的出口状态（由调用方渲染成对应协议的错误形态）。
type searchFailure struct {
	status int
	msg    string
	hint   string
	// kind / retryAfter / emptyContent / err 只给北向适配面（search_adapter.go）用：
	// 它必须把上游故障映射成 DeepSeek 契约里的固定 code（401→500、402→500、
	// 429→429、空正文→404），仅靠 status+msg 无法区分。既有出口（messages /
	// webFetch）不读这些字段，语义不变。
	kind         upstream.ErrKind
	retryAfter   time.Duration
	emptyContent bool
	err          error
}

// searchMetaFromRequest 从入站请求头提取会话头族并补全聚合主键。
//
// 搜索通常由某个会话内的 agent 发起，入站若带 X-Conversation-ID /
// X-Conversation-Request-ID / X-Trace-ID 必须原样透传给上游——上游按会话聚合
// 搜索流量，缺失会被视为请求不完整。客户端没带时才本地生成聚合主键；
// ConversationID 保持空串（不伪造一个假会话，避免污染后台真实会话聚合）。
func searchMetaFromRequest(r *http.Request) upstream.ChatMeta {
	meta := upstream.ChatMeta{
		ConversationID:        strings.TrimSpace(r.Header.Get("X-Conversation-ID")),
		ConversationRequestID: strings.TrimSpace(r.Header.Get("X-Conversation-Request-ID")),
		TraceID:               strings.TrimSpace(r.Header.Get("X-Trace-ID")),
	}
	if meta.ConversationRequestID == "" {
		meta.ConversationRequestID = session.NewMessageID()
	}
	return meta
}

// runSearch 带账号轮转执行一次搜索，成功返回结果，失败返回出口状态。
//
// 轮转语义与 chat 完全一致：PickExcluding → 在途租约 → token 预刷新 →
// 上游调用 → 按 ErrKind 走 applyErrorPolicy → 抖动退避换号。
func (h *Handler) runSearch(ctx context.Context, query string, maxResults int, meta upstream.ChatMeta) (*upstream.SearchOutcome, *searchFailure) {
	return rotateAgentTool(h, ctx, "search", func(acct *auth.Auth) (*upstream.SearchOutcome, error) {
		return h.cfg.Upstream.Search(ctx, acct, query, maxResults, meta)
	})
}

// rotateAgentTool 是 agenttool 家族（搜索 / 网页抓取）共用的轮转内核。
//
// 语义与 chat 完全一致：PickExcluding → 在途租约 → token 预刷新 → 上游调用 →
// 按 ErrKind 走 applyErrorPolicy → 抖动退避换号。两个调用方的差异只有「调谁」，
// 因此把循环抽出来，避免搜索与抓取各维护一份（改一处漏一处的经典来源）。
func rotateAgentTool[T any](h *Handler, ctx context.Context, op string, call func(*auth.Auth) (T, error)) (T, *searchFailure) {
	var zero T
	tried := map[string]bool{}
	var lastErr error
	var lastStatus int
	var lastKind upstream.ErrKind
	var lastRetryAfter time.Duration
	var lastEmptyContent bool

	for i := 0; i < h.cfg.MaxRotate; i++ {
		acct := h.cfg.Pool.PickExcluding(tried)
		if acct == nil {
			break
		}
		tried[acct.UID] = true
		// 在途租约：与 chat 共用同一名额池。搜索/抓取也是真实上游调用，不占名额
		// 会让这类流量绕过 MaxInFlight 限流。
		if !h.cfg.Pool.Acquire(acct.UID) {
			if !rotateBackoff(i, ctx) {
				break
			}
			continue
		}
		// token 临近过期先刷新：与 chat 共用同一 accessToken，把过期 token
		// 打到 agenttool 端点会换回 401，被 applyErrorPolicy 当账号故障处置、
		// 误伤健康号。
		if acct.NeedsRefresh(h.cfg.RefreshSkew) {
			if rerr := h.cfg.Upstream.RefreshToken(acct); rerr != nil {
				h.cfg.Pool.Release(acct.UID)
				lastErr = rerr
				var ue *upstream.Error
				if errors.As(rerr, &ue) {
					lastStatus, lastKind = ue.Status, ue.Kind
					lastRetryAfter, lastEmptyContent = ue.RetryAfter, ue.EmptyContent
					h.applyErrorPolicy(acct.UID, ue.Kind, ue.Msg, "", ue)
				} else {
					h.cfg.Pool.NoteFailures(acct.UID)
					lastStatus = http.StatusServiceUnavailable
				}
				if !rotateBackoff(i, ctx) {
					break
				}
				continue
			}
			if serr := acct.SaveAtomic(); serr != nil {
				// 刷新成功但落盘失败：下次启动会拿旧 token，必须暴露。
				log.Printf("ERR: [server] %s refresh acct=%s: save auth failed: %v",
					op, logfmt.Label(acct.UID, acct.Nickname), serr)
			}
		}

		// 记账：搜索/抓取没有 chatStat，账号信息直接写进 trace，面板才能看出
		// 「这次请求用了哪个号」。出口一并记下：同样走该账号的出口绑定，
		// 「配了代理但没生效」在这条路径上也得能从日志看出来。
		if tr := requestTraceFromContext(ctx); tr != nil {
			tr.account = logfmt.Label(acct.UID, acct.Nickname)
			if h.cfg.Upstream != nil {
				tr.egress = h.cfg.Upstream.EgressLabel(acct)
			}
		}
		// meta 在循环外构造（会话头透传 + 轮级聚合键），此处直接复用：
		// 同一次请求的换号重试属于同一请求，必须复用同一组会话 ID。
		out, serr := call(acct)
		h.cfg.Pool.Release(acct.UID)
		if serr == nil {
			return out, nil
		}
		lastErr = serr
		var ue *upstream.Error
		if errors.As(serr, &ue) {
			lastStatus, lastKind = ue.Status, ue.Kind
			lastRetryAfter, lastEmptyContent = ue.RetryAfter, ue.EmptyContent
			// 与 chat 复用同一错误策略：余额不足/限流/WAF/账号故障各自冷却或熔断，
			// model 传空——这类调用没有模型维度，不写模型级冷却。
			h.applyErrorPolicy(acct.UID, ue.Kind, ue.Msg, "", ue)
		} else {
			// 传输层故障（非上游业务返回）：只喂连败计数，不按业务错误罚。
			h.cfg.Pool.NoteFailures(acct.UID)
			lastStatus = http.StatusServiceUnavailable
		}
		if !rotateBackoff(i, ctx) {
			break
		}
	}

	// 末端出口（与 chat 同口径）：
	//   - 选不到号 / 传输层失败 → 503 no_healthy_account
	//   - 上游错误 → 原文透传；限流语义映射 429，其余保留上游状态码（4xx 透传）
	// gateway_hint 同样与 chat 对齐：本地调度错误给固定提示，上游错误按 Kind 判定，
	// 让运维在一个字段里就能分清「池子没号」和「上游报错」。
	hint := upstream.NoHealthyAccountHint()
	if lastErr == nil {
		return zero, &searchFailure{
			status: http.StatusServiceUnavailable,
			msg:    "all accounts are temporarily unavailable, please retry later",
			hint:   hint,
		}
	}
	status := http.StatusServiceUnavailable
	if lastStatus >= 400 && lastStatus < 500 {
		status = lastStatus
	}
	if lastKind == upstream.ErrSoftRate {
		status = http.StatusTooManyRequests
	}
	var ue *upstream.Error
	if errors.As(lastErr, &ue) {
		// 无模型维度（bareModel 传空、无图片判定），其余判定口径与 chat 一致。
		return zero, &searchFailure{
			status:       status,
			msg:          ue.Msg,
			hint:         h.hintOf(ue.Kind, ue.Msg, "", false, ue),
			kind:         lastKind,
			retryAfter:   lastRetryAfter,
			emptyContent: lastEmptyContent,
			err:          lastErr,
		}
	}
	return zero, &searchFailure{
		status:     status,
		msg:        lastErr.Error(),
		hint:       hint,
		kind:       lastKind,
		retryAfter: lastRetryAfter,
		err:        lastErr,
	}
}
