package pool

import (
	"sync"
	"time"
)

// 上游风控熔断的默认参数。
//
// 2026-11-01 线上实测：00:04 一分钟内 139 个账号同时 11140，峰值一秒 34 个，
// 而 00:00–00:03 没有任何前置请求 —— 上游是**名单式批量处置**：名单早已生成，
// 我们一跑就整片撞上。这种形态下，「单号失败几次就退避」是没有意义的，
// 唯一有效的止损是：**发现被批量处置的迹象就整体停下来**。
//
// 5 分钟 3 次与 Pool 既有的 breaker_threshold=3 同口径，不引入第二套数字。
//
// 2026-12-10 追加第二类信号：**会话被批量吊销**（APISIX 401
// `error="invalid_token"` / `Session has been revoked`，refresh 同时
// 12153 `invalid_grant: refresh token revoked`）。形态与 11140 完全同构：
// 12-10 20:25–20:30 十分钟内 94/100 个号被判死，而 12-10 全天 11140 = 0。
// 处置手段换成了「软踢」（不封号，只作废会话），但「成批出现」这个判据没变，
// 所以并入同一熔断器、同一窗口、同一阈值，只是分开计数以便区分是哪种判决。
const (
	// RiskWindow 滑动窗口长度：统计该窗口内的 11140 / 会话吊销次数。
	RiskWindow = 5 * time.Minute
	// RiskThreshold 窗口内达到该次数即熔断（11140 账号级限制）。
	RiskThreshold = 3
	// RevokeThreshold 窗口内达到该次数即熔断（会话被吊销）。
	// 与 RiskThreshold 同值：两者都是上游对账号的"判决"，不是单号故障，
	// 且一次清单一落地就是两位数，3 已足够灵敏。
	RevokeThreshold = 3
	// RiskCooldown 熔断持续时间。到期后自动恢复（但不会自动重跑队列，
	// 由下一个排程时点决定），给运维留出人工判断的窗口。
	RiskCooldown = 30 * time.Minute
)

// 熔断触发来源（写进 RiskState.Reason，用于日志区分是哪条信号叫停的）。
const (
	RiskReasonBan    = "11140"  // 账号级限制
	RiskReasonRevoke = "revoked" // 会话被吊销
)

// RiskGuard 账号池级别的风控熔断器。
//
// 它只做一件事：记住"最近有没有被上游成批限制"，并把结论提供给自动化入口。
// 刻意不看单个账号的失败率 —— 单号 429/超时是常态，成批 11140 或成批吊销
// 才是灾害。
type RiskGuard struct {
	mu        sync.Mutex
	hits      []time.Time // 窗口内 11140 时刻（升序）
	revokes   []time.Time // 窗口内会话吊销时刻（升序）
	window    time.Duration
	threshold int
	cooldown  time.Duration
	until     time.Time // 熔断截止时刻；零值 = 未熔断
	reason    string    // 最近一次触发熔断的信号
	bans      int64     // 累计 11140 次数（不过期，纯观测）
	revoked   int64     // 累计会话吊销次数（不过期，纯观测）
	trips     int64     // 累计熔断次数（纯观测）
}

// NewRiskGuard 用默认参数构造熔断器。
func NewRiskGuard() *RiskGuard {
	return &RiskGuard{window: RiskWindow, threshold: RiskThreshold, cooldown: RiskCooldown}
}

// noteLocked 把 now 记入 *ring（保留窗口内时刻），返回是否达到阈值。
// 调用方必须持有 g.mu。
func (g *RiskGuard) noteLocked(ring *[]time.Time, now time.Time) bool {
	cut := now.Add(-g.window)
	keep := (*ring)[:0]
	for _, t := range *ring {
		if !t.Before(cut) {
			keep = append(keep, t)
		}
	}
	*ring = append(keep, now)
	return len(*ring) >= g.threshold
}

// tripLocked 进入/续期冷却，返回本次是否**新触发**（用于只告警一次）。
// 调用方必须持有 g.mu。
func (g *RiskGuard) tripLocked(now time.Time, reason string) bool {
	wasTripped := !g.until.IsZero() && now.Before(g.until)
	g.until = now.Add(g.cooldown)
	g.reason = reason
	if !wasTripped {
		g.trips++
		return true
	}
	return false
}

// Note 记录一次 11140。返回 true 表示**本次正好触发**熔断（刚进入冷却期），
// 用于让调用方打一条醒目的日志；已在熔断期内再次命中返回 false（不重复告警）。
func (g *RiskGuard) Note(now time.Time) bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.bans++
	if g.noteLocked(&g.hits, now) {
		return g.tripLocked(now, RiskReasonBan)
	}
	return false
}

// NoteSessionRevoked 记录一次「会话被上游吊销」（401 invalid_token /
// Session has been revoked）。语义与 Note 完全一致，只是计数分桶：
//
//   - 它**不是**单号故障：单号会话过期只会零星出现，成批出现即上游在执行清理；
//   - 它**不可自愈**：refresh 同报 12153 invalid_grant，只能人工重登 ——
//     所以熔断期过后也不能自动重试这批号，熔断的意义是保住还没被点到的号。
func (g *RiskGuard) NoteSessionRevoked(now time.Time) bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.revoked++
	if g.noteLocked(&g.revokes, now) {
		return g.tripLocked(now, RiskReasonRevoke)
	}
	return false
}

// Tripped 报告 now 时刻是否处于熔断期。
func (g *RiskGuard) Tripped(now time.Time) bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return !g.until.IsZero() && now.Before(g.until)
}

// RiskState 熔断状态快照（面板展示 / 排查用）。
type RiskState struct {
	WindowHits       int       `json:"window_hits"`        // 当前窗口内 11140 次数
	RevokeWindowHits int       `json:"revoke_window_hits"` // 当前窗口内会话吊销次数
	Tripped          bool      `json:"tripped"`            // 是否处于熔断期
	Until            time.Time `json:"until"`              // 熔断截止时刻（未熔断为零值）
	Reason           string    `json:"reason"`             // 最近一次触发熔断的信号
	Bans             int64     `json:"bans"`               // 累计 11140 次数
	Revoked          int64     `json:"revoked"`            // 累计会话吊销次数
	Trips            int64     `json:"trips"`              // 累计熔断次数
	Threshold        int       `json:"threshold"`
	WindowSec        int       `json:"window_sec"`
	CooldownS        int       `json:"cooldown_sec"`
}

// Snapshot 返回熔断状态快照。
func (g *RiskGuard) Snapshot(now time.Time) RiskState {
	if g == nil {
		return RiskState{}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	cut := now.Add(-g.window)
	n := 0
	for _, t := range g.hits {
		if !t.Before(cut) {
			n++
		}
	}
	rn := 0
	for _, t := range g.revokes {
		if !t.Before(cut) {
			rn++
		}
	}
	return RiskState{
		WindowHits:       n,
		RevokeWindowHits: rn,
		Tripped:          !g.until.IsZero() && now.Before(g.until),
		Until:            g.until,
		Reason:           g.reason,
		Bans:             g.bans,
		Revoked:          g.revoked,
		Trips:            g.trips,
		Threshold:        g.threshold,
		WindowSec:        int(g.window / time.Second),
		CooldownS:        int(g.cooldown / time.Second),
	}
}

// —— 池级接线（Panel / server 都只持有 *Pool，它是唯一的共享点） ——

// guard 返回池级熔断器，懒初始化（零值 Pool 亦可用）。
func (p *Pool) guard() *RiskGuard {
	if p == nil {
		return nil
	}
	p.riskOnce.Do(func() { p.risk = NewRiskGuard() })
	return p.risk
}

// NoteUpstreamBan 记录一次上游 11140（账号被限制）。返回 true 表示本次触发了熔断，
// 调用方应打一条醒目日志。nil 池安全。
func (p *Pool) NoteUpstreamBan(now time.Time) bool {
	return p.guard().Note(now)
}

// NoteSessionRevoked 记录一次会话被吊销（401 invalid_token）。返回 true 表示本次
// 触发了熔断。nil 池安全。
func (p *Pool) NoteSessionRevoked(now time.Time) bool {
	return p.guard().NoteSessionRevoked(now)
}

// RiskTripped 报告 now 时刻是否处于风控熔断期。自动化入口开跑前调用。
func (p *Pool) RiskTripped(now time.Time) bool {
	return p.guard().Tripped(now)
}

// RiskState 返回熔断状态快照（面板 overview / 排查用）。
func (p *Pool) RiskState(now time.Time) RiskState {
	return p.guard().Snapshot(now)
}
