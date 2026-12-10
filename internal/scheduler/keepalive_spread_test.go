package scheduler

import (
	"context"
	"testing"
	"time"

	"github.com/linguo2625469/workbuddy2api-panel/internal/auth"
	"github.com/linguo2625469/workbuddy2api-panel/internal/pool"
)

// keepaliveSlot 口径（2026-12-10 定）：同号同日幂等、异号分散、异日不同。
// 这三条是错峰的全部价值：幂等保证重入不排两次，分散保证不撞同一秒，
// 异日保证「每天同一时刻」不会变成新的时间指纹。
func TestKeepaliveSlotStableAndSpread(t *testing.T) {
	const win = time.Hour
	day := "20261210"

	a1 := keepaliveSlot("uid-a", day, win)
	if a1 != keepaliveSlot("uid-a", day, win) {
		t.Error("同号同日必须幂等")
	}
	if a1 < 0 || a1 >= win {
		t.Errorf("slot=%v 越界 [0,%v)", a1, win)
	}

	// 100 个号（线上量级）落在 1h 窗口内，至少要有大部分落点互不相同 ——
	// 否则哈希退化成固定值，错峰失效。
	seen := map[time.Duration]int{}
	for i := 0; i < 100; i++ {
		seen[keepaliveSlot(string(rune('a'+i%26))+string(rune('a'+i/26)), day, win)]++
	}
	if len(seen) < 90 {
		t.Errorf("100 个 uid 只有 %d 个不同落点，分布过差", len(seen))
	}

	// 同一个号换一天，落点应当变化（避免每天同一秒）。
	diff := 0
	for i := 0; i < 50; i++ {
		uid := string(rune('a' + i%26))
		if keepaliveSlot(uid, "20261210", win) != keepaliveSlot(uid, "20261211", win) {
			diff++
		}
	}
	if diff < 40 {
		t.Errorf("跨日落点变化过少（%d/50），日期盐没起作用", diff)
	}
}

// 零值/nil 安全：定时任务可能在没有池的配置下被触发（测试、半启动状态）。
func TestRunKeepaliveSpreadNilSafe(t *testing.T) {
	var s *Scheduler
	s.RunKeepaliveSpread(context.Background()) // 不 panic 即通过

	s2 := New(Config{})
	s2.RunKeepaliveSpread(context.Background())
}

// ctx 已取消时，窗口内未轮到的号不应被刷新，且函数要立刻返回（不能等满窗口）。
func TestRunKeepaliveSpreadCancelledReturnsFast(t *testing.T) {
	p := pool.New("")
	for _, uid := range []string{"u-1", "u-2", "u-3"} {
		p.Add(&auth.Auth{UID: uid, AccessToken: "at", RefreshToken: "rt"})
	}
	s := New(Config{Pool: p})

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	done := make(chan struct{})
	go func() {
		s.runKeepaliveSpread(ctx, time.Hour, 1)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("ctx 取消后必须立即返回，实际卡住")
	}
}
