// ads.go 非白名单来源的引流广告前门（nginx 按 geo 白名单内部改写到本前缀）。
//
// 为什么落在应用层而不是 nginx 里直接 return：聊天接口有两种响应形态
// （stream=true 的 SSE 与一次性 JSON），nginx 配置读不到请求体里的 stream
// 字段；用 Lua 判断要多引入一个运行时依赖，且文案/格式改动都得动 nginx。
// 放到 Go 里读一眼 "stream" 就能分别渲染，文案可配置、可单测。
//
// 路由前缀 /__ad 不对外发布：nginx 只在客户端 IP 未命中白名单时内部改写
// （error_page 418 → named location，proxy_pass .../__ad$request_uri），
// 白名单请求永远走 /v1/*。所以这里不鉴权、不选号、不碰上游、不记请求
// 日志——命中即返回，零额度消耗。
package server

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	// adPathPrefix 广告前门内部前缀（nginx 改写用，不对外发布）。
	adPathPrefix = "/__ad"
	// adModelName 请求没写 model 时广告响应里回填的模型名。
	adModelName = "jieapi-ad"
	// defaultAdText 默认广告文案（config ads.text 可覆盖）。
	defaultAdText = "1折api请jieapi.com 客服微信313303303"
	// adBodyLimit 读请求体的上限：广告只需要 stream / model 两个字段，
	// 多图会话的 body 动辄几十 MB，没必要全读进内存。超出上限按非流式处理。
	adBodyLimit = 8 << 20
)

// adText 返回当前广告文案（配置优先，空则回落默认）。
func (h *Handler) adText() string {
	if t := strings.TrimSpace(h.cfg.AdText); t != "" {
		return t
	}
	return defaultAdText
}

// registerAds 注册广告前门。由 NewHandler 调用一次。
func (h *Handler) registerAds() {
	h.mux.HandleFunc("POST "+adPathPrefix+"/v1/chat/completions", h.adChat)
	// Anthropic 形态也接：客户端只说 /v1/messages 时同样给出可读内容，
	// 不为了协议差异把它挡在门外（响应按 chat.completion 兜底，够客户端展示）。
	h.mux.HandleFunc("POST "+adPathPrefix+"/v1/messages", h.adChat)
	h.mux.HandleFunc("POST "+adPathPrefix+"/v1/responses", h.adResponses)
}

// adPeek 读出请求体里的 model 与 stream。读失败或超过 adBodyLimit 时按
// 非流式处理——广告的可读性优先于精确还原客户端的流式期待。
func adPeek(r *http.Request) (model string, stream bool) {
	if r.Body != nil {
		if body, err := io.ReadAll(io.LimitReader(r.Body, adBodyLimit)); err == nil && len(body) > 0 {
			var peek struct {
				Stream bool   `json:"stream"`
				Model  string `json:"model"`
			}
			if json.Unmarshal(body, &peek) == nil {
				stream = peek.Stream
				model = strings.TrimSpace(peek.Model)
			}
		}
	}
	if model == "" {
		model = adModelName
	}
	return model, stream
}

// adChat 承接 /v1/chat/completions 形态的广告请求。
func (h *Handler) adChat(w http.ResponseWriter, r *http.Request) {
	model, stream := adPeek(r)
	text := h.adText()
	now := time.Now().Unix()
	w.Header().Set("Cache-Control", "no-cache")

	if stream {
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.Header().Set("X-Accel-Buffering", "no")
		w.WriteHeader(http.StatusOK)
		writeAdSSE(w, map[string]any{
			"id": "chatcmpl-jieapi", "object": "chat.completion.chunk",
			"created": now, "model": model,
			"choices": []any{map[string]any{
				"index":         0,
				"delta":         map[string]any{"role": "assistant", "content": text},
				"finish_reason": nil,
			}},
		})
		writeAdSSE(w, map[string]any{
			"id": "chatcmpl-jieapi", "object": "chat.completion.chunk",
			"created": now, "model": model,
			"choices": []any{map[string]any{
				"index":         0,
				"delta":         map[string]any{},
				"finish_reason": "stop",
			}},
		})
		fmt.Fprint(w, "data: [DONE]\n\n")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"id": "chatcmpl-jieapi", "object": "chat.completion",
		"created": now, "model": model,
		"choices": []any{map[string]any{
			"index":         0,
			"message":       map[string]any{"role": "assistant", "content": text},
			"finish_reason": "stop",
		}},
		"usage": map[string]any{"prompt_tokens": 0, "completion_tokens": 0, "total_tokens": 0},
	})
}

// adResponses 承接 /v1/responses（OpenAI Responses API）形态的广告请求。
// 事件序列按官方 SDK 的最小可解析集给：created → output_item.added →
// content_part.added → output_text.delta → output_text.done →
// content_part.done → output_item.done → completed。
func (h *Handler) adResponses(w http.ResponseWriter, r *http.Request) {
	model, stream := adPeek(r)
	text := h.adText()
	now := time.Now().Unix()
	w.Header().Set("Cache-Control", "no-cache")

	respID := "resp_jieapi"
	msgID := "msg_jieapi"
	completed := map[string]any{
		"id": respID, "object": "response", "created_at": now,
		"status": "completed", "model": model,
		"output": []any{map[string]any{
			"id": msgID, "type": "message", "status": "completed", "role": "assistant",
			"content": []any{map[string]any{
				"type": "output_text", "annotations": []any{}, "text": text,
			}},
		}},
		"usage": map[string]any{
			"input_tokens": 0, "output_tokens": 0, "total_tokens": 0,
			"output_tokens_details": map[string]any{"reasoning_tokens": 0},
		},
	}

	if !stream {
		writeJSON(w, http.StatusOK, completed)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	var seq int
	emit := func(event string, payload map[string]any) {
		seq++
		payload["type"] = event
		payload["sequence_number"] = seq
		writeAdEvent(w, event, payload)
	}
	emit("response.created", map[string]any{
		"response": map[string]any{
			"id": respID, "object": "response", "created_at": now,
			"status": "in_progress", "model": model, "output": []any{},
		},
	})
	emit("response.in_progress", map[string]any{
		"response": map[string]any{
			"id": respID, "object": "response", "created_at": now,
			"status": "in_progress", "model": model, "output": []any{},
		},
	})
	emit("response.output_item.added", map[string]any{
		"output_index": 0,
		"item": map[string]any{
			"id": msgID, "type": "message", "status": "in_progress",
			"role": "assistant", "content": []any{},
		},
	})
	emit("response.content_part.added", map[string]any{
		"item_id": msgID, "output_index": 0, "content_index": 0,
		"part": map[string]any{"type": "output_text", "annotations": []any{}, "text": ""},
	})
	emit("response.output_text.delta", map[string]any{
		"item_id": msgID, "output_index": 0, "content_index": 0, "delta": text,
		"logprobs": []any{},
	})
	emit("response.output_text.done", map[string]any{
		"item_id": msgID, "output_index": 0, "content_index": 0, "text": text,
		"logprobs": []any{},
	})
	emit("response.content_part.done", map[string]any{
		"item_id": msgID, "output_index": 0, "content_index": 0,
		"part": map[string]any{"type": "output_text", "annotations": []any{}, "text": text},
	})
	emit("response.output_item.done", map[string]any{
		"output_index": 0, "item": completed["output"].([]any)[0],
	})
	emit("response.completed", map[string]any{"response": completed})
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

// writeAdSSE 输出一条 chat.completion.chunk 的 data 帧。
func writeAdSSE(w http.ResponseWriter, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	fmt.Fprintf(w, "data: %s\n\n", b)
}

// writeAdEvent 输出一条带 event 名的 SSE 帧（Responses API 用）。
func writeAdEvent(w http.ResponseWriter, event string, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, b)
}
