// ad_logs.go 「日志」页广告标签页的数据源：非白名单来源的 chat 命中记录。
//
// 记录发生在网关的广告前门（internal/server/ads.go），这里只读快照。
// 与 /panel/api/request_logs 的分工：
//   - request_logs 只收真实代理请求（广告不记请求日志）→ 「请求记录」标签页；
//   - ad_logs 只收广告命中 → 「广告」标签页。
//
// 两个口径互不重叠，加起来就是这张网卡收到的全部 chat 流量。
package panel

import "net/http"

// adLogs 返回广告命中快照（entries 按时间倒序）。
func (p *Panel) adLogs(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, p.cfg.Ads.Snapshot())
}
