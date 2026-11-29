// install_hint_h004_test.go：H-004 签名修正的旧机升级面（2026-11-26）。规则
// 文件里 H-004 是初版签名（`not read yet`——对 ZCode 真实文本「File has not
// been read yet」不命中）且 Enabled → Install 原位升级为代码种子终版；其余
// 条目逐字不变（含用户自定义条目、被用户置 Disabled 且改过签名/文案的种子
// 条目）；升级幂等（二次 install 报告空+文件字节不变）。升级判定只比对
// 「是否等于当前种子」（guard.StaleSeedHints），不依赖历史旧值登记表——本
// 用例即该路径的回归守卫。沿用 install_test.go 假根夹具（零真实环境）。
package cliops

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"zb/internal/guard"
)

// hintJSONByID 逐条取 hint 的 JSON 字节快照（compiled 为 json:"-"，不参与；
// 逐条 JSON 相等=逐字不变）并保序返回 ID。
func hintJSONByID(t *testing.T, rf guard.RulesFile) (byID map[string]string, order []string) {
	t.Helper()
	byID = make(map[string]string, len(rf.Hints))
	for _, h := range rf.Hints {
		b, err := json.Marshal(h)
		if err != nil {
			t.Fatal(err)
		}
		byID[h.ID] = string(b)
		order = append(order, h.ID)
	}
	return byID, order
}

// TestInstallUpgradesH004Signature 旧机升级：H-004 初版签名（Enabled）原位
// 升级为代码种子终版，其余条目逐字不变且顺序原位；二次 install 零触碰。
func TestInstallUpgradesH004Signature(t *testing.T) {
	home := filepath.Join(t.TempDir(), "fakehome-h004")
	exe := fakeExe(t)
	data := filepath.Join(t.TempDir(), "db")
	dataRoot := filepath.Dir(data)

	const (
		oldSig       = `not read yet|modified since read`
		notBeenRead  = "File has not been read yet. Read it first before writing to it."
		modifiedRead = "File has been modified since read, either by the user or by a linter. Read it again before attempting to write it."
	)
	// 旧机形态：种子全在场；H-004 初版签名（Enabled）；H-005 被用户 disable
	// 且签名/文案都改过（disable 态优先，升级不得改写）；另有自定义 H-900。
	// 只改值字段（Signature/Enabled/Context），不解引用写 LessonID 指针。
	old := guard.RulesFile{Hints: append([]guard.Hint(nil), guard.SeedHints()...)}
	for i := range old.Hints {
		switch old.Hints[i].ID {
		case "H-004":
			old.Hints[i].Signature = oldSig
		case "H-005":
			old.Hints[i].Enabled = false
			old.Hints[i].Signature = "String to replace not found anywhere"
			old.Hints[i].Context = "用户改写过的旧文案"
		}
	}
	old.Hints = append(old.Hints, guard.Hint{
		ID: "H-900", Signature: "custom-sig", Context: "用户自定义", Enabled: true})
	if err := guard.SaveRules(dataRoot, old); err != nil {
		t.Fatal(err)
	}

	// 升级前快照（从文件读回，与升级后同口径）。
	beforeRF, err := guard.LoadRules(dataRoot)
	if err != nil {
		t.Fatal(err)
	}
	before, order := hintJSONByID(t, beforeRF)
	if !strings.Contains(before["H-004"], oldSig) {
		t.Fatalf("前置：文件内 H-004 应为初版签名，得 %s", before["H-004"])
	}
	// 修正动机实证：初版签名文件对最大头形态不命中（次形态照常命中）。
	if h, ok := guard.MatchHintOn(beforeRF, notBeenRead, ""); ok {
		t.Fatalf("前置：初版签名对 %q 不应命中，得 %+v", notBeenRead, h)
	}
	if h, ok := guard.MatchHintOn(beforeRF, modifiedRead, ""); !ok || h.ID != "H-004" {
		t.Fatalf("前置：初版签名对 modified since read 应命中 H-004，得 %+v ok=%v", h, ok)
	}

	rep, err := Install(home, exe, data)
	if err != nil {
		t.Fatal(err)
	}
	if rep.HintsSeeded || len(rep.HintsBackfilled) != 0 || rep.HintsRulesBroken {
		t.Fatalf("全量在场不应补种/不应判坏文件，得 seeded=%v backfilled=%v broken=%v",
			rep.HintsSeeded, rep.HintsBackfilled, rep.HintsRulesBroken)
	}
	if len(rep.HintsUpgraded) != 1 || rep.HintsUpgraded[0] != "H-004" {
		t.Fatalf("应只升级 H-004，得 upgraded=%v", rep.HintsUpgraded)
	}

	afterRF, err := guard.LoadRules(dataRoot)
	if err != nil {
		t.Fatal(err)
	}
	after, afterOrder := hintJSONByID(t, afterRF)
	if len(afterOrder) != len(order) {
		t.Fatalf("条目数应不变，前 %d 后 %d", len(order), len(afterOrder))
	}
	var seedH4 guard.Hint
	for _, s := range guard.SeedHints() {
		if s.ID == "H-004" {
			seedH4 = s
		}
	}
	seedJSON, err := json.Marshal(seedH4)
	if err != nil {
		t.Fatal(err)
	}
	untouched := 0
	for i, id := range order {
		if afterOrder[i] != id {
			t.Errorf("条目应原位：第 %d 位前 %s 后 %s", i, id, afterOrder[i])
			continue
		}
		if id == "H-004" {
			if after[id] != string(seedJSON) {
				t.Errorf("H-004 应为代码种子终版:\n得   %s\n期望 %s", after[id], seedJSON)
			}
			continue
		}
		if after[id] != before[id] {
			t.Errorf("条目 %s 应逐字不变:\n前 %s\n后 %s", id, before[id], after[id])
			continue
		}
		untouched++
	}
	t.Logf("逐字不变条目=%d/%d（含自定义 H-900、disabled H-005）", untouched, len(order)-1)
	if untouched != len(order)-1 {
		t.Fatalf("除 H-004 外应全部逐字不变，得 %d/%d", untouched, len(order)-1)
	}
	if !strings.Contains(after["H-900"], "custom-sig") || !strings.Contains(after["H-005"], `"enabled":false`) {
		t.Fatalf("自定义与 disabled 种子应在场且保持原态:\nH-900 %s\nH-005 %s", after["H-900"], after["H-005"])
	}

	// 升级后真实匹配：最大头形态命中 H-004；disabled 条目仍不参与匹配。
	if h, ok := guard.MatchHintOn(afterRF, notBeenRead, ""); !ok || h.ID != "H-004" {
		t.Fatalf("升级后 %q 应命中 H-004，得 %+v ok=%v", notBeenRead, h, ok)
	}
	if h, ok := guard.MatchHintOn(afterRF, modifiedRead, ""); !ok || h.ID != "H-004" {
		t.Fatalf("升级后 modified since read 应仍命中 H-004，得 %+v ok=%v", h, ok)
	}
	if h, ok := guard.MatchHintOn(afterRF, "String to replace not found anywhere", ""); ok {
		t.Fatalf("disabled H-005 不得参与匹配，得 %+v", h)
	}

	// 幂等：二次 install 报告空 + 规则文件字节不变。
	file := guard.RulesFilePath(dataRoot)
	b1, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	rep2, err := Install(home, exe, data)
	if err != nil {
		t.Fatal(err)
	}
	b2, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if rep2.HintsSeeded || len(rep2.HintsBackfilled) != 0 || len(rep2.HintsUpgraded) != 0 || rep2.HintsRulesBroken {
		t.Fatalf("二次 install 应零触碰，得 seeded=%v backfilled=%v upgraded=%v broken=%v",
			rep2.HintsSeeded, rep2.HintsBackfilled, rep2.HintsUpgraded, rep2.HintsRulesBroken)
	}
	if !bytes.Equal(b1, b2) {
		t.Fatal("二次 install 后规则文件字节应不变")
	}
}
