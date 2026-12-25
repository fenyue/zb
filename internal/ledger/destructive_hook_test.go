package ledger

// 敏感面破坏性测试（REQ-019）：提交记号解析（hook.go itemIDRe / AllItemIDs /
// FirstItemID）与提交快照落库（store.go recordCommit payload.items / hook 入口）。
// 假根零真实环境：台账与 git 仓一律 t.TempDir。

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestDestructiveItemIDMarkers 记号解析正/反例表（规范：大写前缀 REQ/BUG+数字，
// ASCII 词边界）。逐一核对 AllItemIDs 与 FirstItemID。
func TestDestructiveItemIDMarkers(t *testing.T) {
	cases := []struct {
		name      string
		in        string
		want      []string
		wantFirst string
	}{
		{"两位编号", "fix: REQ-01", []string{"REQ-01"}, "REQ-01"},
		{"四位编号", "feat: REQ-1234", []string{"REQ-1234"}, "REQ-1234"},
		{"字母紧邻前缀", "XREQ-019", nil, ""},
		{"XBUG 紧邻前缀", "XBUG-002", nil, ""},
		{"数字后紧跟字母", "REQ-019A", nil, ""},
		{"小写 req", "req-019", nil, ""},
		{"小写 bug", "bug-002", nil, ""},
		{"相邻两个", "BUG-001/REQ-002", []string{"BUG-001", "REQ-002"}, "BUG-001"},
		{"重复多次去重", "fix: REQ-019 REQ-019 BUG-001 REQ-019", []string{"REQ-019", "BUG-001"}, "REQ-019"},
		{"全角数字", "REQ-０１９", nil, ""},
		{"中文全角括号", "（REQ-019）", []string{"REQ-019"}, "REQ-019"},
		{"中文直角引号", "「REQ-019」", []string{"REQ-019"}, "REQ-019"},
		{"反引号", "docs: `REQ-019`", []string{"REQ-019"}, "REQ-019"},
		{"双引号", `docs: "REQ-019"`, []string{"REQ-019"}, "REQ-019"},
		{"emoji 紧邻", "🎉REQ-019✅", []string{"REQ-019"}, "REQ-019"},
		{"中文紧邻", "需求REQ-019实现", []string{"REQ-019"}, "REQ-019"},
		{"只有前缀", "REQ-", nil, ""},
		{"空标题", "", nil, ""},
		{"前后连字符", "-REQ-019-", []string{"REQ-019"}, "REQ-019"},
		{"五位编号", "refs REQ-00019", []string{"REQ-00019"}, "REQ-00019"},
		{"冒号句号", "fix: REQ-019. and BUG-002:", []string{"REQ-019", "BUG-002"}, "REQ-019"},
	}
	for _, tc := range cases {
		got := AllItemIDs(tc.in)
		if got == nil {
			t.Errorf("%s: AllItemIDs(%q) 返回 nil，期望非 nil 切片（payload 恒 []）", tc.name, tc.in)
		}
		gotJoin, wantJoin := strings.Join(got, ","), strings.Join(tc.want, ",")
		if gotJoin != wantJoin {
			t.Errorf("%s: AllItemIDs(%q)=%q，期望 %q", tc.name, tc.in, gotJoin, wantJoin)
		}
		if gotFirst := FirstItemID(tc.in); gotFirst != tc.wantFirst {
			t.Errorf("%s: FirstItemID(%q)=%q，期望 %q", tc.name, tc.in, gotFirst, tc.wantFirst)
		}
		if len(got) > 0 && got[0] != FirstItemID(tc.in) {
			t.Errorf("%s: Items 首项 %q != FirstItemID %q（两函数不一致）", tc.name, got[0], FirstItemID(tc.in))
		}
	}
}

// TestDestructiveItemIDEdgeObservations 边界语义记录（左列实际行为 + 观察项；
// 见报告 FINDING/OBS）。
func TestDestructiveItemIDEdgeObservations(t *testing.T) {
	// 1) 连字符续接数字：ASCII \b 视 '-' 为词边界 → REQ-019-01 截断匹配成 REQ-019。
	const hyphen = "feat: REQ-019-01 子任务"
	if got := AllItemIDs(hyphen); strings.Join(got, ",") != "REQ-019" {
		t.Fatalf("REQ-019-01 实际行为变化: %q（原记录 REQ-019）", got)
	}
	t.Logf("[FINDING-P3] AllItemIDs(%q)=%q：子号后缀被截断并误关联到父项（最小修正：FindAllStringIndex 后若紧跟 -\\d 则整段拒绝或保留完整子号）", hyphen, AllItemIDs(hyphen))

	// 2) 下划线粘连：ASCII \b 把 '_' 当词字符 → 整串零命中。
	if got := AllItemIDs("REQ-001_REQ-002"); len(got) != 0 {
		t.Fatalf("REQ-001_REQ-002 实际行为变化: %q（原记录 0 命中）", got)
	}
	t.Logf("[OBS] REQ-001_REQ-002 零命中（_ 属词字符）；REQ-01 提取为 REQ-01 不会关联三位规范号 REQ-001")

	// 3) \x01 控制字符前后均可切词边界。
	if got := AllItemIDs("feat: REQ-019\x01tail"); strings.Join(got, ",") != "REQ-019" {
		t.Errorf("\\x01 标题: AllItemIDs=%q 期望 REQ-019", got)
	}

	// 4) 多行标题（CRLF）：两行记号都会被抽取（git %s 正常折成单行，直接传多行才可见）。
	if got := AllItemIDs("feat: REQ-019\r\nbody REQ-002"); strings.Join(got, ",") != "REQ-019,REQ-002" {
		t.Errorf("CRLF 多行标题: AllItemIDs=%q 期望 REQ-019,REQ-002", got)
	}

	// 5) 非 ASCII 数字（Arabic-Indic）不匹配（\d 仅 ASCII）。
	if got := AllItemIDs("REQ-٠١٩"); len(got) != 0 {
		t.Errorf("Arabic-Indic 数字实际匹配: %q 期望 0 命中", got)
	}

	// 6) 超长标题（约 1MB UTF-8）RE2 线性扫描，无 panic 且耗时可控。
	long := strings.Repeat("长", 300000) + " REQ-019"
	start := time.Now()
	got := AllItemIDs(long)
	elapsed := time.Since(start)
	if strings.Join(got, ",") != "REQ-019" {
		t.Errorf("超长标题 AllItemIDs=%q 期望 REQ-019", got)
	}
	if elapsed > 2*time.Second {
		t.Errorf("超长标题（%d 字节）匹配耗时 %v 超过 2s", len(long), elapsed)
	}
	t.Logf("超长标题 %d 字节匹配耗时 %v", len(long), elapsed)
}

// TestDestructiveRecordCommitPayloadItems 快照落库：payload.items 恒为 JSON
// 数组（无记号=[] 非 null）、多记号去重保序、item_id=首个、subject 往返、
// 快照行落库、同 sha 幂等。
func TestDestructiveRecordCommitPayloadItems(t *testing.T) {
	st, _, _ := newTestStore(t)
	longSubject := strings.Repeat("a", 200*1024) + " REQ-008"
	cases := []struct {
		name         string
		subject      string
		wantItemsRaw string
		wantFirst    string
	}{
		{"多记号去重", "fix: REQ-001 BUG-002 REQ-001", `["REQ-001","BUG-002"]`, "REQ-001"},
		{"无记号", "chore: 无记号", `[]`, ""},
		{"空标题", "", `[]`, ""},
		{"重复单记号", "REQ-010 REQ-010", `["REQ-010"]`, "REQ-010"},
		{"引号反引号控制符换行", "fix: \"REQ-003\" \x01 `REQ-004`\nREQ-005", `["REQ-003","REQ-004","REQ-005"]`, "REQ-003"},
		{"全角数字", "REQ-０１９", `[]`, ""},
		{"CRLF 两行", "feat: REQ-006\r\nbody REQ-007", `["REQ-006","REQ-007"]`, "REQ-006"},
		{"超长标题", longSubject, `["REQ-008"]`, "REQ-008"},
		{"中文emoji", "fix: 中文「REQ-009」🎉", `["REQ-009"]`, "REQ-009"},
		{"连字符子号", "feat: REQ-019-01", `["REQ-019"]`, "REQ-019"},
	}
	for i, tc := range cases {
		sha := fmt.Sprintf("%040x", i+1)
		if err := st.RecordCommit(sha, 1700000000+int64(i), tc.subject, "sess-dt", []string{"a.go"}); err != nil {
			t.Fatalf("%s: RecordCommit: %v", tc.name, err)
		}
		var itemID, payload string
		if err := st.db.QueryRow(`SELECT item_id,payload FROM events WHERE kind='commit' AND ref=?`, sha).Scan(&itemID, &payload); err != nil {
			t.Errorf("%s: 查 commit 事件: %v", tc.name, err)
			continue
		}
		if !json.Valid([]byte(payload)) {
			t.Errorf("%s: payload 非法 JSON: %q", tc.name, payload)
			continue
		}
		var raw map[string]json.RawMessage
		if err := json.Unmarshal([]byte(payload), &raw); err != nil {
			t.Errorf("%s: payload 解析: %v", tc.name, err)
			continue
		}
		if got := string(raw["items"]); got != tc.wantItemsRaw {
			t.Errorf("%s: payload.items=%s，期望 %s（subject=%q）", tc.name, got, tc.wantItemsRaw, tc.subject)
		}
		if itemID != tc.wantFirst {
			t.Errorf("%s: item_id=%q，期望 %q", tc.name, itemID, tc.wantFirst)
		}
		var p struct {
			Subject string `json:"subject"`
		}
		if err := json.Unmarshal([]byte(payload), &p); err != nil || p.Subject != tc.subject {
			t.Errorf("%s: payload.subject 往返失真: gotLen=%d wantLen=%d err=%v", tc.name, len(p.Subject), len(tc.subject), err)
		}
		var n int
		if err := st.db.QueryRow(`SELECT COUNT(*) FROM snapshots WHERE commit_sha=?`, sha).Scan(&n); err != nil || n != 1 {
			t.Errorf("%s: snapshot 行数=%d err=%v 期望 1", tc.name, n, err)
		}
	}
	// 同 sha 重复 RecordCommit 幂等：事件仍 1 条、payload 不被覆盖。
	sha := fmt.Sprintf("%040x", 1)
	if err := st.RecordCommit(sha, 1700000000, "chore: 重复无记号", "sess-dt", nil); err != nil {
		t.Fatalf("重复 RecordCommit: %v", err)
	}
	var cnt int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM events WHERE kind='commit' AND ref=?`, sha).Scan(&cnt); err != nil || cnt != 1 {
		t.Errorf("同 sha 重复 RecordCommit 后事件数=%d err=%v 期望 1", cnt, err)
	}
	var kept string
	_ = st.db.QueryRow(`SELECT payload FROM events WHERE kind='commit' AND ref=?`, sha).Scan(&kept)
	if !strings.Contains(kept, `["REQ-001","BUG-002"]`) {
		t.Errorf("重复 RecordCommit 覆盖了既有 payload: %s", kept)
	}
}

// TestDestructiveRecordHookEventSnapshot 真实临时 git 仓 + 临时台账库走 hook
// 入口（GitHead/GitChangedFiles/RecordHookEvent）验证快照 items/文件/读取一致。
func TestDestructiveRecordHookEventSnapshot(t *testing.T) {
	skipIfNoGit(t)
	st, dataDir, root := newTestStore(t)
	initGitRepo(t, root)
	// 先造一个无记号的基础提交：diff-tree 对 root 提交默认无输出（另见
	// TestDestructiveGitCommitFilesRootCommit），本用例聚焦多记号快照。
	dtCommitFiles(t, root, []string{"base.txt"}, "chore: 初始提交", "2026-12-24T10:00:00Z")
	r1, err := st.AddReq("需求一", "用户", "doing", "", "")
	if err != nil {
		t.Fatal(err)
	}
	r2, err := st.AddReq("需求二", "用户", "doing", "", "")
	if err != nil {
		t.Fatal(err)
	}
	bugID, err := st.AddBug("缺陷一", "P2", "测试", "todo", "")
	if err != nil {
		t.Fatal(err)
	}
	if r1 != "REQ-001" || r2 != "REQ-002" || bugID != "BUG-001" {
		t.Fatalf("编号异常: %s %s %s", r1, r2, bugID)
	}
	const subject = "feat: REQ-001 REQ-002 REQ-001 BUG-001 三记号"
	sha := dtCommitFiles(t, root, []string{"a.txt", "b.txt"}, subject, "2026-12-25T10:00:00Z")
	hSHA, ct, subj, err := GitHead(root, 5*time.Second)
	if err != nil || hSHA != sha || subj != subject {
		t.Fatalf("GitHead: sha=%s subj=%q err=%v（期望 %s/%q）", hSHA, subj, err, sha, subject)
	}
	files := GitChangedFiles(root, 5*time.Second)
	if strings.Join(files, ",") != "a.txt,b.txt" {
		t.Errorf("GitChangedFiles=%q 期望 a.txt,b.txt", files)
	}
	if err := RecordHookEvent(dataDir, root, hSHA, ct, subj, "sess-dt", files, false); err != nil {
		t.Fatalf("RecordHookEvent: %v", err)
	}
	var itemID, payload string
	if err := st.db.QueryRow(`SELECT item_id,payload FROM events WHERE kind='commit' AND ref=?`, sha).Scan(&itemID, &payload); err != nil {
		t.Fatalf("查 commit 事件: %v", err)
	}
	if itemID != "REQ-001" {
		t.Errorf("item_id=%q 期望 REQ-001", itemID)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal([]byte(payload), &raw); err != nil {
		t.Fatalf("payload JSON: %v (%s)", err, payload)
	}
	if got := string(raw["items"]); got != `["REQ-001","REQ-002","BUG-001"]` {
		t.Errorf("接入 hook 后 payload.items=%s，期望 [\"REQ-001\",\"REQ-002\",\"BUG-001\"]", got)
	}
	var sn int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM snapshots WHERE commit_sha=?`, sha).Scan(&sn); err != nil || sn != 1 {
		t.Errorf("快照行数=%d err=%v 期望 1", sn, err)
	}
	for _, id := range []string{"REQ-001", "REQ-002", "BUG-001"} {
		d, err := ReadTraceReqDetail(st.Path(), id)
		if err != nil {
			t.Errorf("%s 详情: %v", id, err)
			continue
		}
		if len(d.Commits) != 1 {
			t.Errorf("%s commits=%d 期望 1", id, len(d.Commits))
			continue
		}
		c := d.Commits[0]
		if c.SHA != sha || c.Via != "snapshot" {
			t.Errorf("%s 提交来源 sha=%s via=%s 期望 %s/snapshot", id, c.SHA, c.Via, sha)
		}
		if strings.Join(c.Files, ",") != "a.txt,b.txt" {
			t.Errorf("%s Files=%q 期望 a.txt,b.txt", id, c.Files)
		}
	}
	bDetail, err := ReadTraceReqDetail(st.Path(), "BUG-001")
	if err != nil {
		t.Fatalf("BUG-001 详情: %v", err)
	}
	commitRows := 0
	for _, ch := range bDetail.Changes {
		if ch.Kind == "commit" {
			commitRows++
		}
	}
	if commitRows != 1 {
		t.Errorf("BUG-001 变化记录 commit 行数=%d 期望 1", commitRows)
	}
}

// TestDestructiveGitCommitFilesChineseQuotePath hook 的 GitCommitFiles 在 git
// 默认配置（core.quotePath 未显式设置=true）下对中文路径输出 C 转义带引号串。
func TestDestructiveGitCommitFilesChineseQuotePath(t *testing.T) {
	skipIfNoGit(t)
	dtIsolateGitConfig(t)
	repo := t.TempDir()
	// 防止 git 向上越界发现外层仓库的 .git（与全局配置隔离配套）。
	t.Setenv("GIT_CEILING_DIRECTORIES", filepath.Dir(repo))
	initGitRepo(t, repo)
	dtCommitFiles(t, repo, []string{"base.txt"}, "chore: 初始提交", "2026-12-24T10:00:00Z")
	const cn = "中文文件.txt"
	sha := dtCommitFiles(t, repo, []string{"a.txt", cn}, "feat: REQ-001 中文文件名", "2026-12-25T10:00:00Z")
	got := GitCommitFiles(repo, sha, 5*time.Second)
	want := []string{"a.txt", cn}
	if !dtSameSet(got, want) {
		t.Errorf("[FINDING-P2] GitCommitFiles 在默认 core.quotePath 下把中文路径 C 转义带引号（hook 快照 Files 同病；最小修正：git 参数加 -c core.quotePath=false 或 -z 解析）: want=%q actual=%q", want, got)
	}
}

// TestDestructiveGitCommitFilesRootCommit 首个提交（无父提交）diff-tree 未带
// --root → 快照 Files 恒空（git show 对 root 提交能列出文件，口径不一致）。
func TestDestructiveGitCommitFilesRootCommit(t *testing.T) {
	skipIfNoGit(t)
	dtIsolateGitConfig(t)
	repo := t.TempDir()
	t.Setenv("GIT_CEILING_DIRECTORIES", filepath.Dir(repo))
	initGitRepo(t, repo)
	sha := dtCommitFiles(t, repo, []string{"a.txt"}, "feat: REQ-001 首个提交", "2026-12-25T10:00:00Z")
	got := GitCommitFiles(repo, sha, 5*time.Second)
	if !dtSameSet(got, []string{"a.txt"}) {
		t.Errorf("[FINDING-P3] root 提交 diff-tree 返回空文件清单: got=%q 期望 [a.txt]（git diff-tree 对无父提交需 --root；gitShowFiles 能列出同提交文件，快照与读层口径不一致）", got)
	}
}
