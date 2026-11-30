package panel

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/linguo2625469/workbuddy2api-panel/internal/adlog"
)

// TestAdLogsFrontendWired 「广告」标签页的前端锚点必须齐：HTML 有 tab 与表格，
// app.js 有加载函数、tab 切换与轮询分支。删了任何一处，标签页会静默空白
// （严格模式 + 静默 catch，页面上看不到报错）。
func TestAdLogsFrontendWired(t *testing.T) {
	html := string(indexHTML)
	for _, want := range []string{
		`id="reqTabs"`, `data-tab="ad"`, `id="reqWrap"`, `id="adWrap"`, `id="adBody"`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("index.html 缺少 %s", want)
		}
	}
	js := string(appJS)
	for _, want := range []string{
		"let reqTab = 'req'", "function applyReqTab()", "async function loadAds()",
		"api('ad_logs')", "reqTab === 'ad'",
	} {
		if !strings.Contains(js, want) {
			t.Errorf("app.js 缺少 %s", want)
		}
	}
}

// TestAdLogsEndpoint 广告标签页的数据源：返回 adlog 快照，鉴权与其余 /panel/api 一致。
func TestAdLogsEndpoint(t *testing.T) {
	rec := adlog.New(10)
	rec.Record(adlog.Hit{IP: "1.2.3.4", Model: "glm-5.2", Stream: true, UA: "ua"})
	p := New(Config{APIKey: "k", Ads: rec})

	req := httptest.NewRequest(http.MethodGet, "/panel/api/ad_logs", nil)
	req.Header.Set("Authorization", "Bearer k")
	rec2 := httptest.NewRecorder()
	p.ServeHTTP(rec2, req)

	if rec2.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec2.Code, rec2.Body.String())
	}
	var got struct {
		Total   int64       `json:"total"`
		Today   int64       `json:"today"`
		Entries []adlog.Hit `json:"entries"`
	}
	if err := json.Unmarshal(rec2.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got.Total != 1 || len(got.Entries) != 1 || got.Entries[0].IP != "1.2.3.4" {
		t.Fatalf("payload = %+v", got)
	}
}

// TestAdLogsEndpointNoRecorder 未接线（Ads=nil）时返回空集而不是 501/崩溃。
func TestAdLogsEndpointNoRecorder(t *testing.T) {
	p := New(Config{APIKey: "k"})
	req := httptest.NewRequest(http.MethodGet, "/panel/api/ad_logs", nil)
	req.Header.Set("Authorization", "Bearer k")
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `"entries":[]`) {
		t.Fatalf("body = %s", rec.Body.String())
	}
}
