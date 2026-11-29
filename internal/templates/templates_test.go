// templates 包单测：固定顺序 / 正文非空 / 登记表与 embed 文件双向一致 /
// 探针与记忆模板的关键契约片段。不跑 python（测试环境不保证解释器存在，
// 真实执行由 CLI 端到端与人工验收覆盖）。
package templates

import (
	"bytes"
	"io/fs"
	"os"
	"strings"
	"testing"
)

// TestListFixedOrder 名字与顺序是 CLI 契约（固定 plan/probe/knowledge/memory）。
func TestListFixedOrder(t *testing.T) {
	got := List()
	want := []string{"plan", "probe", "knowledge", "memory"}
	if len(got) != len(want) {
		t.Fatalf("List 长度=%d want %d", len(got), len(want))
	}
	for i, name := range want {
		if got[i].Name != name {
			t.Fatalf("List[%d]=%q want %q（固定顺序契约）", i, got[i].Name, name)
		}
		if strings.TrimSpace(got[i].Desc) == "" || strings.TrimSpace(got[i].DefaultRel) == "" {
			t.Fatalf("%s 元数据不完整: %+v", name, got[i])
		}
	}
}

func TestGetAllNonEmpty(t *testing.T) {
	for _, it := range List() {
		b, ok := Get(it.Name)
		if !ok {
			t.Fatalf("Get(%q) ok=false", it.Name)
		}
		if len(bytes.TrimSpace(b)) == 0 {
			t.Fatalf("Get(%q) 正文为空", it.Name)
		}
	}
	if _, ok := Get("no-such"); ok {
		t.Fatal("未知名字应 ok=false")
	}
}

// TestAssetsRegistered 防新增 assets 文件漏登记：List 数量 == embed 文件数，
// 且每个 embed 文件都能在 assetFiles 里找到（双向一致）。
func TestAssetsRegistered(t *testing.T) {
	entries, err := fs.ReadDir(assets, "assets")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != len(List()) {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("assets 文件数=%d 与 List 长度=%d 不一致（%v）——新增模板须同步登记", len(entries), len(List()), names)
	}
	registered := make(map[string]bool, len(assetFiles))
	for _, f := range assetFiles {
		registered[f] = true
	}
	for _, e := range entries {
		p := "assets/" + e.Name()
		if !registered[p] {
			t.Fatalf("%s 未在 assetFiles 登记（List 会漏模板）", p)
		}
	}
}

// TestProbeContract 探针模板的调用契约关键行（改模板不得破坏调用方依赖）。
func TestProbeContract(t *testing.T) {
	s := string(MustGet("probe"))
	for _, want := range []string{
		"from __future__ import annotations",
		"import json",
		"ensure_ascii=False",
		`if __name__ == "__main__":`,
		"traceback.print_exc()",
		"parents=True",
		".exists()",
	} {
		if !strings.Contains(s, want) {
			t.Fatalf("probe 模板缺契约片段 %q", want)
		}
	}
}

// TestPlanTemplateInSync 防双份漂移：仓库自用的 task/_TEMPLATE.md 与内置
// plan 模板必须逐字节一致——改计划骨架只改一处时，新项目 init 出的骨架会与
// 本仓规范分叉。包被独立分发（无仓库 task/）时跳过。
func TestPlanTemplateInSync(t *testing.T) {
	disk, err := os.ReadFile("../../task/_TEMPLATE.md")
	if err != nil {
		t.Skipf("仓库计划模板不在（独立分发形态）: %v", err)
	}
	if !bytes.Equal(disk, MustGet("plan")) {
		t.Fatal("task/_TEMPLATE.md 与 assets/plan.md 已漂移：改计划骨架须同步两处（先改 assets，再 zb template init plan --force 落回仓库）")
	}
}

// TestMemoryContract 记忆条目 frontmatter 与 feedback/project 两行提示。
func TestMemoryContract(t *testing.T) {
	s := string(MustGet("memory"))
	for _, want := range []string{
		"name:",
		"description:",
		"metadata:",
		"type:",
		"**Why:**",
		"**How to apply:**",
	} {
		if !strings.Contains(s, want) {
			t.Fatalf("memory 模板缺契约片段 %q", want)
		}
	}
}
