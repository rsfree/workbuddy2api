package upstream

import (
	"testing"
)

// 业务码 / HTTP 状态累计是"上游改规则的预警器"，口径必须稳：
// 业务码与 HTTP 分开记（同一个 429 可能是 14018/14003/6004，混在一起没诊断价值），
// 2xx 不计，快照按次数降序。
func TestBusinessCodeStats(t *testing.T) {
	c := &Client{}
	c.noteBusinessCode(11128)
	c.noteBusinessCode(11128)
	c.noteBusinessCode(14018)
	c.noteBusinessCode(0) // 0 不是异常码，不该记
	c.noteHTTPStatus(429)
	c.noteHTTPStatus(429)
	c.noteHTTPStatus(401)
	c.noteHTTPStatus(200) // 2xx 不该记

	got := c.BusinessCodeStats()
	want := map[string]int64{
		"code=11128": 2,
		"code=14018": 1,
		"http=429":   2,
		"http=401":   1,
	}
	if len(got) != len(want) {
		t.Fatalf("条目数=%d want %d: %+v", len(got), len(want), got)
	}
	for _, e := range got {
		if want[e.Key] != e.Count {
			t.Errorf("%s=%d want %d", e.Key, e.Count, want[e.Key])
		}
	}
	// 降序：首条必须是次数最多的之一（11128 或 http=429，都是 2）。
	if got[0].Count != 2 {
		t.Errorf("应按次数降序，首条=%+v", got[0])
	}
}

// nil Client 必须安全（面板未配置 upstream 时会直接调）。
func TestBusinessCodeStatsNilSafe(t *testing.T) {
	var c *Client
	if got := c.BusinessCodeStats(); len(got) != 0 {
		t.Errorf("nil Client 应返回空，got %+v", got)
	}
	c.noteBusinessCode(11128) // 不 panic 即通过
	c.noteHTTPStatus(401)
}
