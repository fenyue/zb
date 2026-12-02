package httpapi

import (
	"encoding/json"
	"io"
	"net/http"

	"zb/internal/dualdispatch"
)

// dualdispatch_config.go 是双派开关三源配置端点（2026-12-02）：
// GET 回显（缺失/损坏=全关）；POST 部分更新三白名单布尔键（其余键忽略），
// 经全局 withWriteToken 校验 X-ZB-Token，落盘走原子写（tmp+rename）。
// 配置落点与 statusbar 同口径：<DataDir>/dualdispatch/config.json。

func (a *API) handleDualDispatchConfigGet(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":     true,
		"config": dualdispatch.LoadPairConfig(a.dataDir),
	})
}

// handleDualDispatchConfigPost 是 POST /api/dualdispatch/config（withWriteToken
// 已校验 X-ZB-Token）。只认 scout/reviewer/architect 三个布尔键：未提及键
// 保持原值（部分更新），三键非布尔 400 且不落盘，其余键忽略。
func (a *API) handleDualDispatchConfigPost(w http.ResponseWriter, r *http.Request) {
	var m map[string]any
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&m); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求体非法 JSON: " + err.Error()})
		return
	}
	cfg := dualdispatch.LoadPairConfig(a.dataDir)
	for k, v := range m {
		switch k {
		case "scout", "reviewer", "architect":
			b, ok := v.(bool)
			if !ok {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": k + " 须为布尔"})
				return
			}
			switch k {
			case "scout":
				cfg.Scout = b
			case "reviewer":
				cfg.Reviewer = b
			case "architect":
				cfg.Architect = b
			}
		}
	}
	if err := dualdispatch.SavePairConfig(a.dataDir, cfg); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "写配置: " + err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "config": cfg})
}
