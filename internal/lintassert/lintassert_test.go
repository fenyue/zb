package lintassert

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 表驱动正反例矩阵：正例（每模式 ≥3）必须报且模式/关键片段吻合；
// 反例必须零命中（a == b / b == false / !ok 等真实条件是重点反例）。
// 注：测试源码里的 import 是否被使用不影响 parser（未做类型检查）。
func TestAnalyze(t *testing.T) {
	tests := []struct {
		name    string
		code    string
		want    []string // 期望命中的模式序列；nil=必须零命中
		wantMsg string   // 首条命中 Msg 须含的关键片段
	}{
		// —— 恒等比较正例 ——
		{"ident-eql", "package t\n\nfunc f(x int) bool {\n\tif x == x {\n\t\treturn true\n\t}\n\treturn false\n}\n",
			[]string{PatIdentCmp}, "x == x"},
		{"ident-neq", "package t\n\nfunc f(x int) bool {\n\treturn x != x\n}\n",
			[]string{PatIdentCmp}, "!="},
		{"ident-in-expr", "package t\n\nimport \"testing\"\n\nfunc f(t *testing.T, y int) {\n\tt.Error(y == y)\n}\n",
			[]string{PatIdentCmp}, "y == y"},
		{"ident-paren-approx", "package t\n\nfunc f(x int) bool {\n\treturn (x) == x\n}\n",
			[]string{PatIdentCmp}, "近似"},
		{"ident-literal", "package t\n\nfunc f() bool {\n\treturn 1 == 1\n}\n",
			[]string{PatIdentCmp}, "字面量"},
		// —— 恒假/恒真条件正例 ——
		{"if-false", "package t\n\nimport \"testing\"\n\nfunc f(t *testing.T) {\n\tif false {\n\t\tt.Error(\"x\")\n\t}\n}\n",
			[]string{PatFalseCond}, "if"},
		{"if-true", "package t\n\nimport \"testing\"\n\nfunc f(t *testing.T) {\n\tif true {\n\t\tt.Log(\"x\")\n\t}\n}\n",
			[]string{PatTrueCond}, "if"},
		{"for-false", "package t\n\nfunc f() {\n\tfor false {\n\t}\n}\n",
			[]string{PatFalseCond}, "for"},
		{"for-true", "package t\n\nfunc f() {\n\tfor true {\n\t}\n}\n",
			[]string{PatTrueCond}, "for"},
		// —— 反例（必须零命中）——
		{"neg-cmp-vars", "package t\n\nfunc f(a, b int) bool {\n\treturn a == b\n}\n", nil, ""},
		{"neg-cmp-false-var", "package t\n\nfunc f(b bool) bool {\n\treturn b == false\n}\n", nil, ""},
		{"neg-not-ok", "package t\n\nimport \"testing\"\n\nfunc f(t *testing.T, ok bool) {\n\tif !ok {\n\t\tt.Fatal(\"x\")\n\t}\n}\n", nil, ""},
		{"neg-if-neq-vars", "package t\n\nfunc f(a, b int) bool {\n\tif a != b {\n\t\treturn true\n\t}\n\treturn false\n}\n", nil, ""},
		{"neg-for-loop", "package t\n\nfunc f(n int) int {\n\ts := 0\n\tfor i := 0; i < n; i++ {\n\t\ts += i\n\t}\n\treturn s\n}\n", nil, ""},
		{"neg-if-var", "package t\n\nimport \"testing\"\n\nfunc f(t *testing.T, ok bool) {\n\tif ok {\n\t\tt.Log(\"x\")\n\t}\n}\n", nil, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			finds, err := Analyze("x_test.go", []byte(tt.code))
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			if tt.want == nil {
				if len(finds) != 0 {
					t.Fatalf("反例误报 %d 条: %+v", len(finds), finds)
				}
				return
			}
			if len(finds) != len(tt.want) {
				t.Fatalf("命中数 want %d got %d: %+v", len(tt.want), len(finds), finds)
			}
			for i, w := range tt.want {
				if finds[i].Pattern != w {
					t.Errorf("pattern[%d] want %s got %s", i, w, finds[i].Pattern)
				}
			}
			if tt.wantMsg != "" && !strings.Contains(finds[0].Msg, tt.wantMsg) {
				t.Errorf("msg want contains %q got %q", tt.wantMsg, finds[0].Msg)
			}
		})
	}
}

// 位置口径：命中行/列必须指向恒真表达式起点（1-based，go vet 同款）。
func TestAnalyzePositions(t *testing.T) {
	code := "package t\n\nimport \"testing\"\n\nfunc f(t *testing.T, x int) {\n\tif x == x {\n\t\tt.Error(\"a\")\n\t}\n}\n"
	finds, err := Analyze("p_test.go", []byte(code))
	if err != nil {
		t.Fatal(err)
	}
	if len(finds) != 1 {
		t.Fatalf("want 1 got %d: %+v", len(finds), finds)
	}
	if finds[0].Line != 6 || finds[0].Col != 5 {
		t.Fatalf("want 6:5 got %d:%d", finds[0].Line, finds[0].Col)
	}
}

// CollectPaths：目录递归找 _test.go 且跳过 vendor/testdata/点前缀目录；
// 显式根目录本身不受跳过规则影响；非法入产产出 problems。
func TestCollectPaths(t *testing.T) {
	dir := t.TempDir()
	mk := func(rel, content string) {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mk("a_test.go", "package t")
	mk("sub/b_test.go", "package t")
	mk("vendor/c_test.go", "package t")
	mk("testdata/d_test.go", "package t")
	mk(".hidden/e_test.go", "package t")
	mk("plain.go", "package t")

	files, problems := CollectPaths([]string{dir})
	if len(problems) != 0 {
		t.Fatalf("problems: %v", problems)
	}
	want := filepath.Join(dir, "a_test.go") + "," + filepath.Join(dir, "sub", "b_test.go")
	if got := strings.Join(files, ","); got != want {
		t.Fatalf("files got %s want %s", got, want)
	}

	if _, problems = CollectPaths([]string{filepath.Join(dir, "plain.go")}); len(problems) != 1 {
		t.Fatalf("非 _test.go 文件入参应报问题, got %v", problems)
	}
	if _, problems = CollectPaths([]string{filepath.Join(dir, "missing")}); len(problems) != 1 {
		t.Fatalf("不存在的路径应报问题, got %v", problems)
	}
}
