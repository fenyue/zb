// perf.go 实现 GET /api/perf/trend 与 GET /api/dirs（v4.5 观测增强）：
// 性能面板（按日 P50/P90 请求时长 + TTFT P50 + 缓存命中率）与按项目消耗
// top10。两端点只读 ZCode db 直查（分位/聚合口径见 analyze/perfquery.go
// 注释）；ZCode db 未配置/不可读 500，空库 200+空数组（空态是正常态）。
package httpapi

import (
	"net/http"

	"zb/internal/analyze"
)

// dirsTopN 是 /api/dirs 的目录条数上限（契约 top10）。
const dirsTopN = 10

// handlePerfTrend 是 GET /api/perf/trend?days=N（N∈{7,30,0}，0=全部；
// 解析钳制同 errors/trend）。零样本日分位/命中率为 JSON null（指针表达，
// 数值 0 会冒充真实观测）。
func (a *API) handlePerfTrend(w http.ResponseWriter, r *http.Request) {
	if a.zcodeDB == "" {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "ZCode db 路径未配置"})
		return
	}
	list, err := analyze.PerfTrend(a.zcodeDB, parseTrendDays(r))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if list == nil {
		list = []analyze.PerfTrendDay{} // JSON 输出 [] 而非 null
	}
	writeJSON(w, http.StatusOK, map[string]any{"days": list})
}

// handleDirs 是 GET /api/dirs?days=N：窗口目录聚合 top10（in 降序）+
// 全窗口 total_in（含截断外目录，前端可标注覆盖比例）。
func (a *API) handleDirs(w http.ResponseWriter, r *http.Request) {
	if a.zcodeDB == "" {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "ZCode db 路径未配置"})
		return
	}
	dirs, totalIn, err := analyze.DirsTop(a.zcodeDB, parseTrendDays(r), dirsTopN)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if dirs == nil {
		dirs = []analyze.DirUsage{} // JSON 输出 [] 而非 null
	}
	writeJSON(w, http.StatusOK, map[string]any{"dirs": dirs, "total_in": totalIn})
}
