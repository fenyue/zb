// suggest_test.go：tune 建议双文件（内容 tune-suggest-* / 状态
// tune-status-*）读写单测——命名契约防误收、fail-open 跳过、状态合并、
// 重跑不丢决策、并发流转回归（修复轮 major）。
package ops

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func writeSuggest(t *testing.T, d Dirs, name, content string) {
	t.Helper()
	if err := os.MkdirAll(d.Pending, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d.Pending, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

const suggestFixtureA = `{"date":"2026-09-12","items":[` +
	`{"id":"a1","title":"补 Edit 前置读硬规则","level":"高","category":"agents","evidence":"not-read-yet 占 38%","suggestion":"coder.md 加锚点纪律","ts":"2026-09-12 21:31:02"},` +
	`{"id":"a2","title":"scout 输出限行","level":"中","category":"skills","evidence":"输出/输入比 0.31","suggestion":"SKILL.md 加回灌上限","ts":"2026-09-12 21:31:02"}]}`

func TestSuggestPathNaming(t *testing.T) {
	// 命名契约：tune-suggest- 前缀 + .json 扩展——collectTunePending 只收
	// integrate-*.md（前缀+扩展双闸），此断言锁死两不相交。
	d := NewDirs(t.TempDir())
	p := SuggestPath(d, "2026-09-13")
	if filepath.Base(p) != "tune-suggest-2026-09-13.json" {
		t.Fatalf("建议文件名不符契约: %s", p)
	}
}

func TestLoadTuneSuggests(t *testing.T) {
	d := NewDirs(t.TempDir())

	// 目录不存在：空列表（非 nil/非错误——前端 items 断言依赖）。
	got, err := LoadTuneSuggests(d)
	if err != nil || got == nil || len(got) != 0 {
		t.Fatalf("无目录应空列表: %v %v", got, err)
	}

	writeSuggest(t, d, "tune-suggest-2026-09-10.json",
		`{"date":"2026-09-10","items":[{"id":"b1","title":"a","level":"低","category":"c","evidence":"e","suggestion":"s","ts":"t"}]}`)
	writeSuggest(t, d, "tune-suggest-2026-09-12.json", suggestFixtureA)
	writeSuggest(t, d, "tune-suggest-2026-09-11.json", `{bad`) // 坏内容文件：跳过
	// 状态文件：a1 已采纳（旧字符串格式——D2c 升级前历史文件，容错解析）
	// + 孤儿 id（内容文件无，应忽略）。
	writeSuggest(t, d, "tune-status-2026-09-12.json", `{"a1":"accepted","ghost-id":"ignored"}`)
	// 新格式状态值（终态+reason）：b1 已跳过带理由。
	writeSuggest(t, d, "tune-status-2026-09-10.json", `{"b1":{"status":"skipped","reason":"证据不足","ts":"t"}}`)
	writeSuggest(t, d, "tune-status-2026-09-11.json", `{bad`) // 坏状态文件（09-11 内容文件已坏，条目整体不进列表）
	// 坏状态文件 fail-open：内容文件好的日期（09-09），条目回缺省 proposed。
	writeSuggest(t, d, "tune-suggest-2026-09-09.json",
		`{"date":"2026-09-09","items":[{"id":"c9","title":"t","level":"低","category":"c","evidence":"e","suggestion":"s","ts":"t"}]}`)
	writeSuggest(t, d, "tune-status-2026-09-09.json", `{bad`)
	writeSuggest(t, d, "tune-suggest-baddate.json", `{"date":"x","items":[]}`) // 日期不契约：不进列表
	writeSuggest(t, d, "integrate-2026-09-12.md", "# 优化点")                     // 同目录他任务产物：不进列表
	if err := os.MkdirAll(filepath.Join(d.Pending, "tune-suggest-2026-09-08.json"), 0o755); err != nil {
		t.Fatal(err)
	}

	got, err = LoadTuneSuggests(d)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("应只收 3 份契约内容文件（坏 JSON/坏日期/目录/integrate 排除）: %+v", got)
	}
	if got[0].Date != "2026-09-12" || got[1].Date != "2026-09-10" || got[2].Date != "2026-09-09" {
		t.Fatalf("应按 date 降序: %+v", got)
	}
	// 状态合并：a1=状态文件注入（旧字符串值），a2=缺省 proposed，孤儿无展示面。
	if got[0].Items[0].Status != SuggestAccepted || got[0].Items[1].Status != SuggestProposed {
		t.Fatalf("状态合并不符（a1 应 accepted、a2 缺省 proposed）: %+v", got[0].Items)
	}
	// 新格式终态值：b1=skipped+reason（前端理由行数据源）。
	if got[1].Items[0].Status != SuggestSkipped || got[1].Items[0].Reason != "证据不足" {
		t.Fatalf("新格式状态值合并不符: %+v", got[1].Items[0])
	}
	// 坏状态文件 fail-open：c9 回缺省 proposed，不阻塞列表。
	if got[2].Items[0].Status != SuggestProposed {
		t.Fatalf("坏状态文件应回缺省 proposed: %+v", got[2].Items[0])
	}
	// 内容文件即便带 status 字段也以状态文件/缺省为准（headless 契约无此
	// 字段）——内容写 "accepted" 而状态文件是 skipped：终值应仍 skipped。
	writeSuggest(t, d, "tune-suggest-2026-09-10.json",
		`{"date":"2026-09-10","items":[{"id":"b1","title":"a","level":"低","category":"c","evidence":"e","suggestion":"s","status":"accepted","ts":"t"}]}`)
	got, _ = LoadTuneSuggests(d)
	if got[1].Items[0].Status != SuggestSkipped {
		t.Fatalf("内容文件的 status 字段应被忽略（状态文件 skipped 胜出）: %+v", got[1].Items[0])
	}
}

func TestSetTuneSuggestStatus(t *testing.T) {
	d := NewDirs(t.TempDir())

	// 参数校验（纵深防御：handler 层已先挡一道）。
	if _, err := SetTuneSuggestStatus(d, "2026/09/12", "id", SuggestAccepted); err == nil ||
		errors.Is(err, ErrSuggestNotFound) {
		t.Fatalf("非法 date 应格式错误: %v", err)
	}
	if _, err := SetTuneSuggestStatus(d, "2026-09-12", "id", "bogus"); err == nil {
		t.Fatal("非法 status 应报错")
	}
	// 终态是 impl 任务专属回写值：用户按钮入口拒绝（防伪造终态）。
	for _, term := range []string{SuggestImplemented, SuggestSkipped, SuggestProposed} {
		if _, err := SetTuneSuggestStatus(d, "2026-09-12", "id", term); err == nil {
			t.Fatalf("用户入口应拒绝终态/初始态 %s", term)
		}
	}
	// 内容文件缺失哨兵。
	_, err := SetTuneSuggestStatus(d, "2026-09-12", "x", SuggestAccepted)
	if !errors.Is(err, ErrSuggestNotFound) {
		t.Fatalf("缺内容文件应 ErrSuggestNotFound: %v", err)
	}

	writeSuggest(t, d, "tune-suggest-2026-09-12.json", suggestFixtureA)
	before, _ := os.ReadFile(filepath.Join(d.Pending, "tune-suggest-2026-09-12.json"))
	_, err = SetTuneSuggestStatus(d, "2026-09-12", "nope", SuggestIgnored)
	if !errors.Is(err, ErrSuggestItemNotFound) {
		t.Fatalf("缺条目应 ErrSuggestItemNotFound: %v", err)
	}

	got, err := SetTuneSuggestStatus(d, "2026-09-12", "a2", SuggestIgnored)
	if err != nil {
		t.Fatal(err)
	}
	if got.Items[0].Status != SuggestProposed || got.Items[1].Status != SuggestIgnored {
		t.Fatalf("回显应为合并后形状（a1 缺省、a2 ignored）: %+v", got.Items)
	}
	// 只写状态文件：内容文件字节级不变（重跑覆盖内容不碰用户决策的前提）。
	after, _ := os.ReadFile(filepath.Join(d.Pending, "tune-suggest-2026-09-12.json"))
	if string(before) != string(after) {
		t.Fatalf("内容文件不应被改写:\n前: %s\n后: %s", before, after)
	}
	// 状态文件落盘且可再读（原子写无半截）。
	if _, serr := os.Stat(filepath.Join(d.Pending, "tune-status-2026-09-12.json")); serr != nil {
		t.Fatalf("状态文件应存在: %v", serr)
	}
	back, err := LoadTuneSuggests(d)
	if err != nil || len(back) != 1 || back[0].Items[1].Status != SuggestIgnored {
		t.Fatalf("落盘后再读不符: %+v %v", back, err)
	}

	// 重跑场景（本次改造核心）：同日 headless 重写内容文件（新增 a3、
	// 幸存 a1/a2），既有流转状态必须保留。
	writeSuggest(t, d, "tune-suggest-2026-09-12.json",
		`{"date":"2026-09-12","items":[`+
			`{"id":"a1","title":"补 Edit 前置读硬规则","level":"高","category":"agents","evidence":"e","suggestion":"s","ts":"t"},`+
			`{"id":"a2","title":"scout 输出限行","level":"中","category":"skills","evidence":"e","suggestion":"s","ts":"t"},`+
			`{"id":"a3","title":"新增建议","level":"低","category":"global","evidence":"e","suggestion":"s","ts":"t"}]}`)
	back, err = LoadTuneSuggests(d)
	if err != nil || len(back) != 1 || len(back[0].Items) != 3 {
		t.Fatalf("重跑后列表不符: %+v %v", back, err)
	}
	want := map[string]string{"a1": SuggestProposed, "a2": SuggestIgnored, "a3": SuggestProposed}
	for _, it := range back[0].Items {
		if it.Status != want[it.ID] {
			t.Fatalf("重跑后状态漂移: %+v（期望 %v）", back[0].Items, want)
		}
	}

	// 旧字符串格式状态文件（D2c 升级前历史文件）可继续流转：新写值升级为
	// 对象结构，旧值条目语义保留。
	writeSuggest(t, d, "tune-suggest-2026-09-14.json",
		`{"date":"2026-09-14","items":[{"id":"c1","title":"t","level":"低","category":"c","evidence":"e","suggestion":"s","ts":"t"}]}`)
	writeSuggest(t, d, "tune-status-2026-09-14.json", `{"c1":"accepted"}`)
	if _, err := SetTuneSuggestStatus(d, "2026-09-14", "c1", SuggestIgnored); err != nil {
		t.Fatalf("旧格式状态文件应可流转: %v", err)
	}
	back14, _ := LoadTuneSuggests(d)
	for _, sg := range back14 {
		if sg.Date == "2026-09-14" && sg.Items[0].Status != SuggestIgnored {
			t.Fatalf("旧格式流转后应 ignored: %+v", sg.Items[0])
		}
	}

	// 坏状态文件：写路径 fail-closed（用户决策唯一载体，静默覆盖=丢决策）。
	writeSuggest(t, d, "tune-status-2026-09-13.json", `{bad`)
	writeSuggest(t, d, "tune-suggest-2026-09-13.json", `{"date":"2026-09-13","items":[{"id":"c1","title":"t","level":"低","category":"c","evidence":"e","suggestion":"s","ts":"t"}]}`)
	if _, err := SetTuneSuggestStatus(d, "2026-09-13", "c1", SuggestAccepted); err == nil {
		t.Fatal("坏状态文件应显式报错（fail-closed）")
	}

	// 目录无 .tmp-* 残留（rename 成功路径清残）。
	entries, _ := os.ReadDir(d.Pending)
	for _, e := range entries {
		if len(e.Name()) > 5 && e.Name()[:5] == ".tmp-" {
			t.Fatalf("临时文件残留: %s", e.Name())
		}
	}
}

// TestImplLock：impl 任务锁语义——占锁互斥（token 凭据）、释放按归属校验
// （blocker 回归：A 锁陈化被 B 覆盖后，A 的 defer 不得误删 B 锁）、续期仅
// 本人锁生效、15min 陈锁覆盖（崩溃残留兜底）、ImplRunning 与锁一致、
// 内容坏/旧格式视同陈锁。
func TestImplLock(t *testing.T) {
	d := NewDirs(t.TempDir())
	now := time.Now()

	if run := ImplRunning(d, now); run {
		t.Fatal("无锁应不在跑")
	}
	tokA, ok := TryAcquireImplLock(d, now)
	if !ok || tokA == "" {
		t.Fatal("首占应成功且返回 token")
	}
	if _, ok := TryAcquireImplLock(d, now.Add(time.Minute)); ok {
		t.Fatal("锁未过期时二占应失败（在跑）")
	}
	if !ImplRunning(d, now.Add(time.Minute)) {
		t.Fatal("锁未过期应报告在跑")
	}
	if ImplRunning(d, now.Add(ImplLockTTL+time.Minute)) {
		t.Fatal("锁过期应不在跑")
	}
	// 续期：本人 token 刷新后 TTL 重新计时。
	RefreshImplLock(d, tokA, now.Add(time.Minute))
	if !ImplRunning(d, now.Add(time.Minute+ImplLockTTL-time.Minute)) {
		t.Fatal("续期后应以新时刻判 TTL")
	}
	// 他人 token 续期无效。
	RefreshImplLock(d, "not-mine", now.Add(time.Hour))
	// blocker 竞态回归：A 跑超 TTL 锁陈化 → B 覆盖占锁 → A 退出 defer
	// Release（带 A token）不得删 B 的锁（否则 C 可再拉起=B/C 双跑）。
	tokB, ok := TryAcquireImplLock(d, now.Add(ImplLockTTL+time.Minute))
	if !ok || tokB == tokA {
		t.Fatal("陈锁应可被 B 覆盖且 token 互异")
	}
	ReleaseImplLock(d, tokA) // A 的 defer：锁已归 B——不得删除
	if !ImplRunning(d, now.Add(ImplLockTTL+2*time.Minute)) {
		t.Fatal("A 释放不得误删 B 的锁（B 仍在跑）")
	}
	ReleaseImplLock(d, tokB) // B 自己释放：生效
	if ImplRunning(d, now.Add(ImplLockTTL+2*time.Minute)) {
		t.Fatal("B 释放后应不在跑")
	}
	ReleaseImplLock(d, tokB) // 幂等（无锁不报错）
	// 内容坏（非 "RFC3339 token"）与旧格式（纯 RFC3339）均视同陈锁可覆盖。
	var tokStale string
	for _, content := range []string{"garbage", now.Format(time.RFC3339)} {
		if err := os.WriteFile(filepath.Join(d.Pending, "tune-impl.lock"), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		tokC, ok := TryAcquireImplLock(d, now)
		if !ok {
			t.Fatalf("坏/旧格式锁内容应视同陈锁可覆盖: %q", content)
		}
		tokStale = tokC
	}
	// 本人 token 释放后可再占（错误 token 释放不生效——归属校验）。
	ReleaseImplLock(d, "wrong-token")
	if _, ok := TryAcquireImplLock(d, now); ok {
		t.Fatal("错误 token 释放不得腾出锁位")
	}
	ReleaseImplLock(d, tokStale)
	if tok, ok := TryAcquireImplLock(d, now); !ok || tok == "" {
		t.Fatal("释放后应可再占")
	}
}

// TestParseSuggestStatus：状态文件值结构新旧两式解析+非法值整体报错。
func TestParseSuggestStatus(t *testing.T) {
	m, err := parseSuggestStatus([]byte(`{"a":{"status":"accepted","reason":"r","ts":"t"},"b":"ignored"}`))
	if err != nil {
		t.Fatal(err)
	}
	if m["a"].Status != SuggestAccepted || m["a"].Reason != "r" || m["b"].Status != SuggestIgnored || m["b"].Reason != "" {
		t.Fatalf("新旧两式解析不符: %+v", m)
	}
	for _, bad := range []string{`{"a":123}`, `{"a":true}`, `notjson`} {
		if _, err := parseSuggestStatus([]byte(bad)); err == nil {
			t.Fatalf("非法值应报错: %s", bad)
		}
	}
}

// TestSuggestConcurrent：修复轮 major 回归——双 goroutine 并发流转同日
// 不同 id，必须双双成功且最终状态均落盘（无锁时 Windows rename 竞争报
// Access denied，或败者以旧 map 覆盖胜者静默丢更新）。
func TestSuggestConcurrent(t *testing.T) {
	d := NewDirs(t.TempDir())
	writeSuggest(t, d, "tune-suggest-2026-09-12.json", suggestFixtureA)

	const workers = 8 // 超过两路，覆盖同刻多请求竞争窗口
	var wg sync.WaitGroup
	errCh := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			id := "a1"
			status := SuggestAccepted
			if i%2 == 1 {
				id, status = "a2", SuggestIgnored
			}
			if _, err := SetTuneSuggestStatus(d, "2026-09-12", id, status); err != nil {
				errCh <- err
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("并发流转不应出错（rename 竞争/锁失效）: %v", err)
	}
	// 最终一致性：每条状态均为两者之一（无静默丢更新=每条都落了终值）。
	got, err := LoadTuneSuggests(d)
	if err != nil || len(got) != 1 {
		t.Fatalf("并发后再读失败: %+v %v", got, err)
	}
	for _, it := range got[0].Items {
		if it.ID == "a1" && it.Status != SuggestAccepted {
			t.Fatalf("a1 终态应为 accepted: %+v", got[0].Items)
		}
		if it.ID == "a2" && it.Status != SuggestIgnored {
			t.Fatalf("a2 终态应为 ignored: %+v", got[0].Items)
		}
	}
}
