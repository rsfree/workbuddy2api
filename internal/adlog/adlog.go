// Package adlog 记录非白名单来源命中的引流广告请求（进程内环形缓冲）。
//
// 为什么放进程内而不是读 nginx 的 ad.log：容器只挂了 auths/data/config.json，
// 看不到宿主的 /www/wwwlogs；为了一张表格给容器加日志挂载，既扩大了容器的
// 可见面，又要把 nginx 日志格式的解析脆弱性搬进 Go。命中广告本来就发生在
// 网关进程里，就地记一笔最省事。
//
// 代价是重启清零（面板展示"本次进程启动以来"），与 request_logs 的内存部分
// 同语义；总数/今日计数用 int64 单独累计，不受环形缓冲容量限制。
package adlog

import (
	"sync"
	"time"
)

// DefaultCap 环形缓冲默认容量。广告是低频事件（同一来源通常隔几秒一次），
// 500 条足够覆盖面板翻看的需求，又不会把常驻内存做大。
const DefaultCap = 500

// Hit 一次广告命中。
type Hit struct {
	Time   time.Time `json:"time"`
	IP     string    `json:"ip"`
	UA     string    `json:"ua"`
	Model  string    `json:"model"`
	Stream bool      `json:"stream"`
}

// Recorder 广告命中记录器。零值不可用，用 New 构造；nil 指针安全
// （Record/Snapshot 都判空），便于测试与「未启用」路径。
type Recorder struct {
	mu    sync.Mutex
	cap   int
	hits  []Hit
	total int64
	today int64
	day   string // 今日计数所属日期（本地时区 2006-01-02）
}

// New 构造记录器；capacity <= 0 回落 DefaultCap。
func New(capacity int) *Recorder {
	if capacity <= 0 {
		capacity = DefaultCap
	}
	return &Recorder{cap: capacity}
}

// Record 记一次命中（溢满时丢最旧的一条）。h.Time 为零值时取当前时间。
func (r *Recorder) Record(h Hit) {
	if r == nil {
		return
	}
	if h.Time.IsZero() {
		h.Time = time.Now()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if day := h.Time.Format("2006-01-02"); day != r.day {
		r.day = day
		r.today = 0
	}
	r.total++
	r.today++
	if len(r.hits) >= r.cap {
		copy(r.hits, r.hits[1:])
		r.hits[len(r.hits)-1] = h
		return
	}
	r.hits = append(r.hits, h)
}

// Snapshot 广告命中快照：entries 按时间倒序（最新在前），total/today 为累计数。
type Snapshot struct {
	Total   int64 `json:"total"`
	Today   int64 `json:"today"`
	Entries []Hit `json:"entries"`
}

// Snapshot 返回当前快照。Entries 恒非 nil（前端不必判空）。
func (r *Recorder) Snapshot() Snapshot {
	if r == nil {
		return Snapshot{Entries: []Hit{}}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]Hit, len(r.hits))
	for i, j := 0, len(r.hits)-1; i < len(r.hits); i, j = i+1, j-1 {
		out[i] = r.hits[j]
	}
	return Snapshot{Total: r.total, Today: r.today, Entries: out}
}
