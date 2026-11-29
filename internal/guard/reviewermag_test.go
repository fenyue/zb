// reviewermag_test.go：reviewer 弹夹纯断言表驱动测试（零 IO，全内存）。

package guard

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestHasLessonRefs(t *testing.T) {
	cases := []struct {
		name   string
		prompt string
		refs   []string
		want   bool
	}{
		{"含 #句柄", "先读教训 #ce1e 的根因", []string{"#ce1e", "标题前缀"}, true},
		{"含裸句柄", "教训 ce1e 说要先 Read", []string{"#ce1e"}, true},
		{"句柄大小写不敏感", "handle CE1E 已核", []string{"#ce1e"}, true},
		{"含标题前缀", "按「guard 弹夹三条铁律」执行", []string{"#ce1e", "guard 弹夹三条"}, true},
		{"全不含", "实现弹夹判定逻辑", []string{"#ce1e", "标题前缀"}, false},
		{"refs 空", "任意 prompt", nil, false},
		{"refs 含空串跳过", "任意 prompt", []string{"", "  "}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := HasLessonRefs(c.prompt, c.refs); got != c.want {
				t.Fatalf("HasLessonRefs(%q)=%v want %v", c.prompt, got, c.want)
			}
		})
	}
}

func TestMagRefKeysAndEntryLine(t *testing.T) {
	// 标题前缀取前 8 rune：中文按 rune 不撕裂；摘要行取前 80 rune
	//（标题 90 rune > 80 才构成截断面）。
	title := strings.Repeat("弹", magSummaryRunes+10)
	keys := MagRefKeys("ce1e", title)
	if keys[0] != "#ce1e" {
		t.Fatalf("keys[0]=%q want #ce1e", keys[0])
	}
	if keys[1] != strings.Repeat("弹", magTitleRefRunes) {
		t.Fatalf("标题前缀=%q（rune=%d）want 前 %d rune", keys[1], utf8.RuneCountInString(keys[1]), magTitleRefRunes)
	}
	line := MagEntryLine("ce1e", title)
	if !strings.HasPrefix(line, "#ce1e ") {
		t.Fatalf("文案行缺句柄前缀：%q", line)
	}
	summary := strings.TrimPrefix(line, "#ce1e ")
	if utf8.RuneCountInString(summary) != magSummaryRunes {
		t.Fatalf("摘要行 rune=%d want %d", utf8.RuneCountInString(summary), magSummaryRunes)
	}
	// 短标题/短摘要原样保留不补齐。
	if got := MagEntryLine("h1", "短"); got != "#h1 短" {
		t.Fatalf("短摘要行=%q", got)
	}
}

func TestMagDenyReason(t *testing.T) {
	r := MagDenyReason([]string{"#ce1e 摘要甲", "#bbbb 摘要乙"})
	for _, sub := range []string{"2 条", "#ce1e 摘要甲", "#bbbb 摘要乙", "重发"} {
		if !strings.Contains(r, sub) {
			t.Fatalf("文案缺 %q：%q", sub, r)
		}
	}
	// 超长条目清单整体按 reasonMaxRunes 截断（与既有 Deny 同协议）。
	var many []string
	for i := 0; i < 200; i++ {
		many = append(many, MagEntryLine("hxxx", strings.Repeat("长", 90)))
	}
	if got := utf8.RuneCountInString(MagDenyReason(many)); got > reasonMaxRunes {
		t.Fatalf("超长文案 rune=%d 超 reasonMaxRunes=%d", got, reasonMaxRunes)
	}
}
