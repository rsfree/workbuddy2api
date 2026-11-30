package adlog

import (
	"testing"
	"time"
)

// TestRecordAndSnapshotOrder 快照按时间倒序（最新在前），总数/今日同步累计。
func TestRecordAndSnapshotOrder(t *testing.T) {
	r := New(10)
	base := time.Date(2026, 11, 30, 22, 0, 0, 0, time.Local)
	r.Record(Hit{Time: base, IP: "1.1.1.1", Model: "m1"})
	r.Record(Hit{Time: base.Add(time.Second), IP: "2.2.2.2", Model: "m2", Stream: true})

	s := r.Snapshot()
	if s.Total != 2 || s.Today != 2 {
		t.Fatalf("total/today = %d/%d, want 2/2", s.Total, s.Today)
	}
	if len(s.Entries) != 2 || s.Entries[0].IP != "2.2.2.2" || s.Entries[1].IP != "1.1.1.1" {
		t.Fatalf("entries order = %+v", s.Entries)
	}
	if !s.Entries[0].Stream {
		t.Error("stream flag lost")
	}
}

// TestRingDropsOldest 超过容量后丢最旧，total 继续累计。
func TestRingDropsOldest(t *testing.T) {
	r := New(2)
	base := time.Date(2026, 11, 30, 22, 0, 0, 0, time.Local)
	for i := 0; i < 5; i++ {
		r.Record(Hit{Time: base.Add(time.Duration(i) * time.Second), IP: "ip" + string(rune('0'+i))})
	}
	s := r.Snapshot()
	if s.Total != 5 {
		t.Fatalf("total = %d, want 5", s.Total)
	}
	if len(s.Entries) != 2 {
		t.Fatalf("len(entries) = %d, want 2", len(s.Entries))
	}
	// 最新在前：ip4、ip3；ip0..ip2 已被挤出。
	if s.Entries[0].IP != "ip4" || s.Entries[1].IP != "ip3" {
		t.Fatalf("entries = %+v", s.Entries)
	}
}

// TestTodayResetsOnNewDay 跨日时今日计数归零，累计数不清。
func TestTodayResetsOnNewDay(t *testing.T) {
	r := New(10)
	d1 := time.Date(2026, 11, 30, 23, 0, 0, 0, time.Local)
	d2 := d1.Add(2 * time.Hour) // 次日 01:00
	r.Record(Hit{Time: d1})
	r.Record(Hit{Time: d1})
	r.Record(Hit{Time: d2})

	s := r.Snapshot()
	if s.Total != 3 {
		t.Fatalf("total = %d, want 3", s.Total)
	}
	if s.Today != 1 {
		t.Fatalf("today = %d, want 1 (跨日重置)", s.Today)
	}
}

// TestNilRecorderSafe 未接线时 nil 记录器不 panic，快照返回空集且 entries 非 nil。
func TestNilRecorderSafe(t *testing.T) {
	var r *Recorder
	r.Record(Hit{IP: "1.1.1.1"})
	s := r.Snapshot()
	if s.Total != 0 || s.Entries == nil || len(s.Entries) != 0 {
		t.Fatalf("nil snapshot = %+v", s)
	}
}

// TestZeroTimeFilled 未填时间时用当前时间，且计入今日。
func TestZeroTimeFilled(t *testing.T) {
	r := New(4)
	r.Record(Hit{IP: "1.1.1.1"})
	s := r.Snapshot()
	if len(s.Entries) != 1 || s.Entries[0].Time.IsZero() {
		t.Fatalf("entries = %+v", s.Entries)
	}
	if s.Today != 1 {
		t.Fatalf("today = %d, want 1", s.Today)
	}
}
