package ledger

// 读层部署行可读 + 提交行按提交时间（2026-12-25 REQ-019 修正）：
// deploy via=exe/cmd/无 via 三种正文与 Commit 字段；commit 事件 ts 与
// commit_unix 不同时，变化记录与时间线取 commit_unix。

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestTraceDeployTextAndCommitTime(t *testing.T) {
	st, _, _ := newTestStore(t)
	r1, err := st.AddReq("需求一", "用户", "doing", "", "")
	if err != nil {
		t.Fatal(err)
	}
	shaA := strings.Repeat("a", 40)
	shaB := strings.Repeat("b", 40)
	shaC := strings.Repeat("c", 40)
	ctA := time.Date(2026, 12, 25, 3, 0, 0, 0, time.UTC).Unix()
	ctB := time.Date(2026, 12, 25, 5, 0, 0, 0, time.UTC).Unix()

	// 两笔提交事件 ts 完全相同（钩子事后一次性补记），提交时间 A 早 B 晚
	sameTs := "2026-12-25T04:00:00.000000000Z"
	insertEventRaw(t, st, sameTs, "commit", r1, shaA, "commit:"+shaA,
		fmt.Sprintf(`{"sha":%q,"subject":"feat: REQ-001 A","commit_unix":%d,"files":"a.go","items":["REQ-001"]}`, shaA, ctA))
	insertEventRaw(t, st, sameTs, "commit", r1, shaB, "commit:"+shaB,
		fmt.Sprintf(`{"sha":%q,"subject":"feat: REQ-001 B","commit_unix":%d,"files":"b.go","items":["REQ-001"]}`, shaB, ctB))

	// 三种部署事件：via=exe（modified=true）/ via=exe（modified=false）/ via=cmd / 无 via 老事件
	insertEventRaw(t, st, "2026-12-25T06:00:00.000000000Z", "deploy", "", shaB, "deploy:exe-t:"+shaB,
		fmt.Sprintf(`{"sha":%q,"via":"exe","modified":true}`, shaB))
	insertEventRaw(t, st, "2026-12-25T06:01:00.000000000Z", "deploy", "", shaB, "deploy:exe-f:"+shaB,
		fmt.Sprintf(`{"sha":%q,"via":"exe","modified":false}`, shaB))
	insertEventRaw(t, st, "2026-12-25T06:02:00.000000000Z", "deploy", "", shaA, "deploy:cmd:"+shaA,
		fmt.Sprintf(`{"sha":%q,"via":"cmd"}`, shaA))
	insertEventRaw(t, st, "2026-12-25T06:03:00.000000000Z", "deploy", "", shaC, "deploy:old:"+shaC,
		fmt.Sprintf(`{"sha":%q}`, shaC))

	detail, err := ReadTraceReqDetail(st.Path(), r1)
	if err != nil {
		t.Fatalf("ReadTraceReqDetail: %v", err)
	}
	type row struct{ text, commit, ts string }
	var commits []row
	var deploys []row
	for _, ch := range detail.Changes {
		if ch.Kind == "commit" {
			commits = append(commits, row{ch.Text, ch.Commit, ch.Ts})
		}
		if ch.Kind == "deploy" {
			deploys = append(deploys, row{ch.Text, ch.Commit, ch.Ts})
		}
	}
	if len(commits) != 2 {
		t.Fatalf("commit 变化行=%d 期望 2: %+v", len(commits), commits)
	}
	// 变化记录按提交时间倒序：B(05:00) 在 A(03:00) 之前
	if !strings.Contains(commits[0].text, shaB[:7]) || !strings.Contains(commits[1].text, shaA[:7]) {
		t.Fatalf("commit 行未按 commit_unix 倒序: %+v", commits)
	}
	if commits[0].ts != formatRFC3339(time.Unix(ctB, 0)) {
		t.Fatalf("commit 行时间应取 commit_unix: got=%q want=%q", commits[0].ts, formatRFC3339(time.Unix(ctB, 0)))
	}
	if commits[1].ts != formatRFC3339(time.Unix(ctA, 0)) {
		t.Fatalf("commit 行时间应取 commit_unix: got=%q want=%q", commits[1].ts, formatRFC3339(time.Unix(ctA, 0)))
	}

	wantDeploys := []row{
		{"部署：对应提交 " + shaA[:7], shaA[:7], "2026-12-25T06:02:00.000000000Z"},
		{"部署：程序构建自 " + shaB[:7], shaB[:7], "2026-12-25T06:01:00.000000000Z"},
		{"部署：程序构建自 " + shaB[:7] + "（含未提交改动）", shaB[:7], "2026-12-25T06:00:00.000000000Z"},
	}
	if len(deploys) != len(wantDeploys) {
		t.Fatalf("deploy 变化行=%d 期望 %d: %+v", len(deploys), len(wantDeploys), deploys)
	}
	for i, want := range wantDeploys {
		if deploys[i] != want {
			t.Fatalf("deploy 变化行[%d]=%+v 期望 %+v", i, deploys[i], want)
		}
	}
	// 老事件（无 via）不挂 REQ-001（shaC 无提交事件），但时间线正文应为「对应提交」
	tl, err := ReadTraceTimeline(st.Path(), "", 0, 0, "")
	if err != nil {
		t.Fatalf("ReadTraceTimeline: %v", err)
	}
	oldSeen := false
	for _, it := range tl.Items {
		if it.Kind == "commit" {
			want := formatRFC3339(time.Unix(ctA, 0))
			if it.Commit == shaA[:7] && it.Ts != want {
				t.Fatalf("时间线 commit 行 ts 应取 commit_unix: got=%q want=%q", it.Ts, want)
			}
		}
		if it.Kind == "deploy" && it.Commit == shaC[:7] {
			oldSeen = true
			if it.Text != "部署：对应提交 "+shaC[:7] {
				t.Fatalf("老 deploy 事件正文=%q 期望「对应提交」", it.Text)
			}
		}
	}
	if !oldSeen {
		t.Fatalf("时间线缺老 deploy 事件: %+v", tl.Items)
	}
}
