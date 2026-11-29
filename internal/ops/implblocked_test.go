// implblocked_test.go：T8 独立补验——impl 无 key 的 blocked 记录必须落
// runs.jsonl（验收矩阵 6 的显式要求：既有 TestRunImpl 只断言了 rec.Status，
// 未验 JSONL 留痕行）。零真实环境：假根 fixture，假 server 零请求即断言
// （无 key 不得有任何 API 拉起）。
package ops

import (
	"context"
	"testing"
)

func TestRunImplNoKeyBlockedRunRecorded(t *testing.T) {
	fa := &fakeAnthropic{}
	r, dirs := newImplFixture(t, fa, 8, nil)
	// 覆写空 key（fixture 默认注入 sk-test）——模拟用户未配 key。
	if err := SaveSecret(dirs, Secret{}); err != nil {
		t.Fatal(err)
	}
	rec := r.RunImpl(context.Background(), "2026-09-14", "tok")
	if rec.Status != "blocked" || rec.Note != "api key not set" {
		t.Fatalf("无 key 应 blocked+原因: %+v", rec)
	}
	if fa.count() != 0 {
		t.Fatalf("无 key 不得拉起 agent（假 server 收到 %d 请求）", fa.count())
	}
	runs, err := ListRuns(dirs)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, rc := range runs {
		if rc.Task == TaskImpl && rc.Status == "blocked" {
			found = true
			if rc.Turns != 0 || rc.TokensIn != 0 || rc.SessionID != "" {
				t.Fatalf("blocked 行不应带 agent 留痕: %+v", rc)
			}
		}
	}
	if !found {
		t.Fatalf("runs.jsonl 应含 impl blocked 行: %+v", runs)
	}
}
