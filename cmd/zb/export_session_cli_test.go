// cmd 包测试：export-session 的 flag/位置参数预拆（splitFlagValueArgs）。
// 原 bug：Go flag 遇首个位置参数即停，`zb export-session 关键词 -o x.md`
// 的 -o 被吞成位置参数、flag 静默失效——后置值参必须预拆（用例 1 回归锚）。
package main

import (
	"reflect"
	"testing"
)

func TestSplitFlagValueArgs(t *testing.T) {
	vf := map[string]bool{"o": true, "zcode-db": true, "browser": true, "tool-output-limit": true}
	cases := []struct {
		name     string
		args     []string
		wantFlag []string
		wantPos  []string
	}{
		{"-o 后置（原 bug 回归）", []string{"关键词", "-o", "x.md"}, []string{"-o", "x.md"}, []string{"关键词"}},
		{"-o=x 等号形态不吞下一个", []string{"-o=x.md", "ref"}, []string{"-o=x.md"}, []string{"ref"}},
		{"-- 终止符后全归位置段", []string{"-o", "x.md", "--", "-weird", "ref"}, []string{"-o", "x.md"}, []string{"-weird", "ref"}},
		{"bool flag 不吞后随位置参数", []string{"--list", "ref"}, []string{"--list"}, []string{"ref"}},
		{"尾部悬空 -o 不越界", []string{"ref", "-o"}, []string{"-o"}, []string{"ref"}},
		{"普通无 flag 场景", []string{"a", "b"}, nil, []string{"a", "b"}},
		{"值参在前的常规形态", []string{"-o", "x.md", "ref"}, []string{"-o", "x.md"}, []string{"ref"}},
		{"长名值参双横线形态", []string{"--zcode-db", "/tmp/db.sqlite", "ref"}, []string{"--zcode-db", "/tmp/db.sqlite"}, []string{"ref"}},
	}
	for _, tc := range cases {
		flagArgs, posArgs := splitFlagValueArgs(tc.args, vf)
		if !reflect.DeepEqual(flagArgs, tc.wantFlag) || !reflect.DeepEqual(posArgs, tc.wantPos) {
			t.Errorf("%s: got flag=%v pos=%v, want flag=%v pos=%v",
				tc.name, flagArgs, posArgs, tc.wantFlag, tc.wantPos)
		}
	}
}
