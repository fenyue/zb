// remove_cli_test.go：zb remove 命令级测试（假根沙箱=临时 data 目录；
// stdin 注入 strings.Reader 模拟交互确认，零真实环境）。
package main

import (
	"bytes"
	"strconv"
	"strings"
	"testing"

	"zb/internal/store"
)

// removeSetup 建 3 条：lesson general/1、general/2（走 cmdAdd 真实 CLI 路径）
// + knowledge experiment/topic-x（AddEntry 直建——CLI 通道的 body 详细度校验与
// remove 无关，不必绕行）。返回 data 目录与 id 映射。
func removeSetup(t *testing.T) (string, map[string]int64) {
	t.Helper()
	data := t.TempDir()
	for _, args := range [][]string{
		{"--data", data, "general", "09-20", "标题甲", "根因甲", "修复甲"},
		{"--data", data, "general", "09-20", "标题乙", "根因乙", "修复乙"},
	} {
		if err := cmdAdd(args); err != nil {
			t.Fatalf("cmdAdd: %v", err)
		}
	}
	s, err := store.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.AddEntry(store.Payload{
		Kind: store.KindKnowledge, Shard: "experiment", Ref: "topic-x",
		Title: "kb 标题", Summary: "kb 摘要", Aliases: "kb别名",
		DateRaw: "09-20", DateNorm: "2026-09-20", Body: "kb 正文",
	}); err != nil {
		t.Fatalf("AddEntry knowledge: %v", err)
	}
	ids := map[string]int64{}
	for _, e := range mustListStore(t, s) {
		ids[e.Kind+"/"+e.Shard+"/"+e.Ref] = e.ID
	}
	return data, ids
}

func mustListStore(t *testing.T, s *store.Store) []store.Entry {
	t.Helper()
	es, err := s.ListEntries("")
	if err != nil {
		t.Fatal(err)
	}
	return es
}

func countEntries(t *testing.T, data string) int {
	t.Helper()
	s, err := store.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	return len(mustListStore(t, s))
}

func TestRemoveInteractiveConfirm(t *testing.T) {
	t.Run("输y=删除", func(t *testing.T) {
		data, ids := removeSetup(t)
		var out bytes.Buffer
		if err := removeRun([]string{"--data", data, "--kind", "lesson", "--id",
			strconv.FormatInt(ids["lesson/general/1"], 10)}, strings.NewReader("y\n"), &out); err != nil {
			t.Fatalf("remove: %v", err)
		}
		txt := out.String()
		if !strings.Contains(txt, "共 1 条") || !strings.Contains(txt, "确认删除？[y/N]") ||
			!strings.Contains(txt, "标题甲") || !strings.Contains(txt, "全量快照") {
			t.Fatalf("输出应含清单+确认提示+恢复说明:\n%s", txt)
		}
		if got := countEntries(t, data); got != 2 {
			t.Fatalf("删后应剩 2 条，得 %d", got)
		}
	})
	t.Run("输n=取消零删除", func(t *testing.T) {
		data, ids := removeSetup(t)
		var out bytes.Buffer
		err := removeRun([]string{"--data", data, "--kind", "lesson", "--id",
			strconv.FormatInt(ids["lesson/general/1"], 10)}, strings.NewReader("n\n"), &out)
		if err == nil || !strings.Contains(err.Error(), "已取消") {
			t.Fatalf("输 n 应取消报错，得 %v", err)
		}
		if got := countEntries(t, data); got != 3 {
			t.Fatalf("取消后应仍 3 条，得 %d", got)
		}
	})
	t.Run("EOF默认拒绝", func(t *testing.T) {
		data, ids := removeSetup(t)
		var out bytes.Buffer
		err := removeRun([]string{"--data", data, "--kind", "lesson", "--id",
			strconv.FormatInt(ids["lesson/general/1"], 10)}, strings.NewReader(""), &out)
		if err == nil || !strings.Contains(err.Error(), "已取消") {
			t.Fatalf("EOF 应默认拒绝，得 %v", err)
		}
		if got := countEntries(t, data); got != 3 {
			t.Fatalf("EOF 拒绝后应仍 3 条，得 %d", got)
		}
	})
}

func TestRemoveYesBatch(t *testing.T) {
	data, ids := removeSetup(t)
	id1, id2 := ids["lesson/general/1"], ids["lesson/general/2"]
	var out bytes.Buffer
	if err := removeRun([]string{"--data", data, "--kind", "lesson", "--ids",
		strconv.FormatInt(id1, 10) + "," + strconv.FormatInt(id2, 10), "--yes"},
		strings.NewReader(""), &out); err != nil {
		t.Fatalf("批量 --yes: %v", err)
	}
	txt := out.String()
	// --yes 也必须先打印全量清单（确认对象=完整事实，领域致命项 2）。
	if !strings.Contains(txt, "共 2 条") || !strings.Contains(txt, "标题甲") || !strings.Contains(txt, "标题乙") {
		t.Fatalf("--yes 输出应含全量清单:\n%s", txt)
	}
	if got := countEntries(t, data); got != 1 {
		t.Fatalf("批量删后应剩 1 条（knowledge），得 %d", got)
	}
	// changelog 尾应 2 条 delete 事件（快照留档）。
	s, err := store.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	evs, err := s.ReadEvents()
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) < 2 || evs[len(evs)-2].Op != store.OpDelete || evs[len(evs)-1].Op != store.OpDelete {
		t.Fatalf("changelog 尾应 2 条 delete，得 %v", evs)
	}
	// 再删同 id：报「不存在」（main 的 err→exit 1 路径承担退出码）。
	if err := removeRun([]string{"--data", data, "--kind", "lesson", "--id",
		strconv.FormatInt(id1, 10), "--yes"}, strings.NewReader(""), &out); err == nil ||
		!strings.Contains(err.Error(), "不存在") {
		t.Fatalf("重复删应报不存在，得 %v", err)
	}
}

func TestRemoveValidation(t *testing.T) {
	data, ids := removeSetup(t)
	id1 := ids["lesson/general/1"]
	kbID := ids["knowledge/experiment/topic-x"]
	if kbID == 0 {
		t.Fatal("knowledge 条目未建立")
	}
	var out bytes.Buffer
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"kind 必填", []string{"--data", data, "--id", "1"}, "--kind"},
		{"kind 非法", []string{"--data", data, "--kind", "other", "--id", "1"}, "--kind"},
		{"寻址必填", []string{"--data", data, "--kind", "lesson"}, "只能给一个"},
		{"id/ids 同给", []string{"--data", data, "--kind", "lesson", "--id", "1", "--ids", "2"}, "只能给一个"},
		{"ids 非法段", []string{"--data", data, "--kind", "lesson", "--ids", "1,x", "--yes"}, "非正整数"},
		{"ids 重复", []string{"--data", data, "--kind", "lesson", "--ids", "1,1", "--yes"}, "重复"},
		{"不存在", []string{"--data", data, "--kind", "lesson", "--id", "99999", "--yes"}, "不存在"},
		{"kind 不符", []string{"--data", data, "--kind", "knowledge",
			"--id", strconv.FormatInt(id1, 10), "--yes"}, "不符"},
	}
	for _, c := range cases {
		err := removeRun(c.args, strings.NewReader(""), &out)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: 期望错误含 %q，得 %v", c.name, c.want, err)
		}
	}
	// 全部拒绝路径零删除。
	if got := countEntries(t, data); got != 3 {
		t.Fatalf("拒绝路径应零删除，得 %d 条", got)
	}
}
