// codestats.go 上游业务码累计计数器（2026-12-10）。
//
// 解决的是一个观测缺口：上游把处置手段从 11140（硬封）换成 401 session revoked
// 之后，我们只能从"账号被踢"这个结果倒推，看不到任何一个中间信号。如果上游哪天
// 再改判定规则（新增校验码、把某个码从"放行"改成"拒绝"），等发现时通常已经损失
// 一批号了。
//
// 这里把每个出现的业务码 / HTTP 4xx 状态累计下来，面板 overview 直接暴露。
// 用法是**看跳变**：某个码从 0 变成每天几十次、或者出现从未见过的码，
// 就是上游改规则的信号 —— 那时候再去对齐对应那一层，才是有依据的投入。
//
// 实现取向：热路径（doJSON）每次请求最多记两次，用 sync.Map + atomic.Int64
// 而不是全局互斥锁；基数很小（业务码几十个），内存可忽略。
package upstream

import (
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
)

// codeCounter 单码计数器。
type codeCounter struct{ n atomic.Int64 }

// codeStats 业务码 / 状态码累计。键名约定：
//   - 业务码："code=<n>"（上游信封 code 非 0）
//   - HTTP  : "http=<n>"（状态码 ≥400，含 APISIX 的无信封 HTML 拦截）
type codeStats struct {
	biz sync.Map // string -> *codeCounter
}

// note 累加一次键。
func (s *codeStats) note(key string) {
	if s == nil {
		return
	}
	v, ok := s.biz.Load(key)
	if !ok {
		v, _ = s.biz.LoadOrStore(key, &codeCounter{})
	}
	v.(*codeCounter).n.Add(1)
}

// snapshot 返回键 -> 次数（调用方拿到的是一份独立副本）。
func (s *codeStats) snapshot() map[string]int64 {
	out := map[string]int64{}
	if s == nil {
		return out
	}
	s.biz.Range(func(k, v any) bool {
		out[k.(string)] = v.(*codeCounter).n.Load()
		return true
	})
	return out
}

// CodeStat 一个码的累计条目（面板按次数降序展示）。
type CodeStat struct {
	Key   string `json:"key"`
	Count int64  `json:"count"`
}

// BusinessCodeStats 返回上游业务码 / HTTP 4xx 累计，按次数降序。
//
// nil Client 返回空切片（面板在未配置 upstream 时也能安全调用）。
func (c *Client) BusinessCodeStats() []CodeStat {
	if c == nil {
		return nil
	}
	raw := c.codes.snapshot()
	out := make([]CodeStat, 0, len(raw))
	for k, v := range raw {
		out = append(out, CodeStat{Key: k, Count: v})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Key < out[j].Key
	})
	return out
}

// noteBusinessCode 记一次业务码（env.Code != 0）。
func (c *Client) noteBusinessCode(code int) {
	if c == nil || code == 0 {
		return
	}
	c.codes.note("code=" + strconv.Itoa(code))
}

// noteHTTPStatus 记一次 HTTP 状态（≥400）。业务码非零的响应已由
// noteBusinessCode 记过，这里会再记一次 HTTP —— 两者是不同维度
// （同一个 429 可能是 14018、14003、6004，区分开才有诊断价值）。
func (c *Client) noteHTTPStatus(status int) {
	if c == nil || status < 400 {
		return
	}
	c.codes.note("http=" + strconv.Itoa(status))
}
