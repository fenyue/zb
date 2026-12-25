package ledger

// CLI 层（裁决 9）：位置参数形态（update <CODE> …）+退出码 0/2/3/4
//（0 成功 / 2 用法与定位错 / 3 锁排队超时 / 4 库与备份全损；其余内部
// 错误按惯例 1——裁决未定义面）。子命令：add-req/add-bug/update/note/
// checkpoint/resume/list/show/export/migrate/projects/doctor/restore。
//
// 项目定位：--project DIR（缺省 cwd）→ CanonicalRoot → project-id。
// 数据定位：--data DIR（缺省 paths.DBDir()，与 store/ops 同源）。

import (
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"zb/internal/paths"
)

// usageText 子命令帮助（zb ledger 无参时打印）。
const usageText = `zb ledger — 项目台账 CLI（每项目一库 <data>/ledger/<project-id>.db）

用法:
  zb ledger add-req <标题> [--source S] [--status 待办] [--deliverable D] [--detail D] [--project D]
                                                  开需求项（自动取号 REQ-xxx，打印 CODE）
  zb ledger add-bug <标题> [--severity P1] [--found F] [--status 待办] [--detail D] [--project D]
                                                  开缺陷项（级别缺省 P2）
  zb ledger update <CODE> [--title T] [--status S] [--source S] [--deliverable D]
                     [--severity P] [--found F] [--detail D] [--project D]
                                                  更新条目（同状态=no-op 合并零事件）
  zb ledger note <CODE> <文本> [--project D]      追加条目备注（events 流）
  zb ledger checkpoint <叙事...> [--session S] [--project D]
                                                  写续接点（手动叙事；narrative≤2KB/总≤4KB）
  zb ledger resume [--project D] [--data D]       续接四段（续接点/开放项/事件/计划文件；
                                                  坏库降级 exit 2 并提示 doctor）
  zb ledger list [--kind req|bug|all] [--status S1,S2] [--pending] [--project D]
                                                  列表（状态可用中文别名/slug）
  zb ledger show <CODE> [--project D]             条目详情+事件流
  zb ledger export [-o FILE] [--project D]        导出 md 快照（缺省 stdout）
  zb ledger migrate [--src LEDGER.md] [--detail-dir D] [--dry-run] [--project D]
                                                  md 台账迁移（列名定位+rowhash 幂等+
                                                  解析守卫+md 归档注记）
  zb ledger sync-export [--out FILE] [--project D] [--data D]
                                                  全量导出 jsonl 同步载体（meta 头+reqs/bugs/
                                                  events 全行；缺省 stdout；只读）
  zb ledger sync-apply <载体文件> [--project D] [--data D]
                                                  单事务合并载体（events 补缺/条目 LWW；
                                                  冲突 exit 3 列清单零写入；损坏载体
                                                  exit 2 零写入）
  zb ledger projects [--data D]                   列台账库（元信息/未决计数/孤儿标记）
  zb ledger init [--project D] [--data D]         建库（幂等；打印库路径与项目根）
  zb ledger doctor [--project D] [--data D]       体检（完整性/备份三份/校验账比对）
  zb ledger restore [--force] [--project D] [--data D]
                                                  从 .bak1→2→3 首个有效还原
                                                  （健康库须 --force；全损 exit 4）

状态：todo/doing/fixing/delivered/accepted/shelved/void（中文别名待办/进行/
修复中/已交付/已验收/搁置/作废）；未决口径=todo/doing/fixing。
退出码：0 成功 / 2 用法或定位错 / 3 锁排队超时 / 4 库与备份全损。
`

// Run 是 cmd/zb 的 "ledger" 子命令入口；返回进程退出码。
func Run(args []string) int {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, usageText)
		return 2
	}
	code, err := runSub(args[0], args[1:])
	if err != nil {
		fmt.Fprintf(os.Stderr, "zb ledger %s: %v\n", args[0], err)
	}
	return code
}

// reorderPositionals Go flag 包遇首个非 flag 参数即停止解析——而裁决 9 的
// 位置参数形态（add-req <标题> --source S / update <CODE> --status S）要求
// flag 可跟在位置参数之后。前置扫描：flag（含其值）前置、位置参数后置，
// 再交 fs.Parse。bool flag（IsBoolFlag 接口判定）不吃下一个 token；
// --flag=value 自带值；未知 flag 交给 fs.Parse 报错（exit 2）。
func reorderPositionals(fs *flag.FlagSet, args []string) []string {
	boolFlag := func(tok string) bool {
		f := fs.Lookup(strings.TrimLeft(tok, "-"))
		if f == nil {
			return false
		}
		bv, ok := f.Value.(interface{ IsBoolFlag() bool })
		return ok && bv.IsBoolFlag()
	}
	var flags, pos []string
	for i := 0; i < len(args); i++ {
		tok := args[i]
		if strings.HasPrefix(tok, "-") && len(tok) > 1 {
			flags = append(flags, tok)
			if !strings.Contains(tok, "=") && !boolFlag(tok) &&
				i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				flags = append(flags, args[i+1])
				i++
			}
			continue
		}
		pos = append(pos, tok)
	}
	return append(flags, pos...)
}

// runSub 单子命令执行：返回 (退出码, 已打印的诊断错误)。
func runSub(sub string, args []string) (int, error) {
	fs := flag.NewFlagSet("ledger "+sub, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	data := fs.String("data", paths.DBDir(), "数据目录（台账库所在数据根；缺省运行时解析）")
	project := fs.String("project", "", "项目根目录（缺省当前工作目录）")
	var (
		fSource, fStatus, fDeliv, fDetail, fSev, fFound, fTitle, fSession string
		fKind, fOut, fSrc, fDetailDir                                     string
		fPending, fDryRun, fForce                                         bool
	)
	switch sub {
	case "add-req":
		fs.StringVar(&fSource, "source", "", "来源")
		fs.StringVar(&fStatus, "status", "", "状态（缺省待办）")
		fs.StringVar(&fDeliv, "deliverable", "", "验收/交付物")
		fs.StringVar(&fDetail, "detail", "", "详情")
		fs.StringVar(&fSession, "session", "", "会话 id（事件归属；缺省空）")
	case "add-bug":
		fs.StringVar(&fSev, "severity", "", "级别 P0~P3（缺省 P2）")
		fs.StringVar(&fFound, "found", "", "发现途径/日期")
		fs.StringVar(&fStatus, "status", "", "状态（缺省待办）")
		fs.StringVar(&fDetail, "detail", "", "详情")
		fs.StringVar(&fSession, "session", "", "会话 id")
	case "update":
		fs.StringVar(&fTitle, "title", "", "新标题")
		fs.StringVar(&fStatus, "status", "", "新状态")
		fs.StringVar(&fSource, "source", "", "新来源（req）")
		fs.StringVar(&fDeliv, "deliverable", "", "新验收/交付物（req）")
		fs.StringVar(&fSev, "severity", "", "新级别（bug）")
		fs.StringVar(&fFound, "found", "", "新发现途径（bug）")
		fs.StringVar(&fDetail, "detail", "", "新详情")
		fs.StringVar(&fSession, "session", "", "会话 id")
	case "note":
		fs.StringVar(&fSession, "session", "", "会话 id")
	case "checkpoint":
		fs.StringVar(&fSession, "session", "", "会话 id（缺省空=匿名）")
	case "resume":
	case "list":
		fs.StringVar(&fKind, "kind", "all", "req|bug|all")
		fs.StringVar(&fStatus, "status", "", "状态过滤（逗号分隔，中文别名/slug）")
		fs.BoolVar(&fPending, "pending", false, "只列未决（todo/doing/fixing）")
	case "show":
	case "export":
		fs.StringVar(&fOut, "o", "", "输出文件（缺省 stdout）")
	case "migrate":
		fs.StringVar(&fSrc, "src", "", "源 LEDGER.md（缺省 <project>/LEDGER.md）")
		fs.StringVar(&fDetailDir, "detail-dir", "", "明细 md 目录（缺省 <project>/ledger）")
		fs.BoolVar(&fDryRun, "dry-run", false, "只解析报告不落库")
	case "projects":
	case "init":
	case "doctor":
	case "restore":
		fs.BoolVar(&fForce, "force", false, "健康库强制还原")
	case "sync-export":
		fs.StringVar(&fOut, "out", "", "输出文件（缺省 stdout）")
	case "sync-apply":
	default:
		fmt.Fprint(os.Stderr, usageText)
		return 2, fmt.Errorf("未知子命令 %q", sub)
	}
	if err := fs.Parse(reorderPositionals(fs, args)); err != nil {
		fmt.Fprint(os.Stderr, usageText)
		return 2, fmt.Errorf("参数解析: %w", err)
	}
	root := *project
	if root == "" {
		var err error
		root, err = os.Getwd()
		if err != nil {
			return 2, err
		}
	}

	// 不需健康库句柄的子命令（doctor/restore 恰恰要面对坏库——通用 Open
	// 的 DDL 会先被拒，必须在此先行分派，禁走下方 Open）。
	switch sub {
	case "projects":
		return cmdProjects(*data, os.Stdout)
	case "doctor":
		checks, derr := Doctor(*data, root)
		if derr != nil {
			return 1, derr
		}
		fails := 0
		for _, c := range checks {
			mark := "PASS"
			if !c.Pass {
				mark = "FAIL"
				fails++
			}
			fmt.Printf("[%s] %s: %s\n", mark, c.Name, c.Detail)
		}
		fmt.Printf("ledger doctor: %d 项，%d FAIL\n", len(checks), fails)
		if fails > 0 {
			return 1, nil
		}
		return 0, nil
	case "resume":
		// 坏库/孤儿库容面（验收 4 降级支）：resume 自管 Open，失败降级输出
		// 可用段+doctor 提示 exit 2——须在通用 Open 之前分派（同 doctor/restore）。
		return cmdResume(*data, root, os.Stdout)
	case "restore":
		picked, rerr := Restore(*data, root, fForce)
		if rerr != nil {
			switch {
			case errors.Is(rerr, ErrHealthyNeedsForce):
				return 2, rerr
			case errors.Is(rerr, ErrAllLoss):
				return 4, rerr
			}
			return 1, rerr
		}
		fmt.Printf("已还原自 %s\n", picked)
		return 0, nil
	}

	// 有状态子命令需要打开库（不存在即创建；project-id 碰撞在 Open 强校验）。
	st, err := Open(*data, root)
	if err != nil {
		if errors.Is(err, ErrProjectMismatch) {
			return 2, err
		}
		return 1, err
	}
	defer st.Close()

	switch sub {
	case "init":
		// 幂等建库：Open 已确保目录/schema/meta 就位，此处只回显库路径与项目根。
		fmt.Printf("台账库: %s\n项目根: %s\n", st.Path(), st.Root())
		return 0, nil
	case "add-req":
		pos := fs.Args()
		if len(pos) != 1 {
			fmt.Fprint(os.Stderr, usageText)
			return 2, errors.New("用法: zb ledger add-req <标题>")
		}
		id, err := st.AddReq(pos[0], fSource, fStatus, fDeliv, fDetail)
		if err != nil {
			if backupRotateCommittedWarn(err) {
				return 0, nil // 写已提交仅备份轮转失败：告警后勿重试出口
			}
			return usageOrInternal(err), err
		}
		fmt.Printf("已开需求项 %s\n", id)
		return 0, nil
	case "add-bug":
		pos := fs.Args()
		if len(pos) != 1 {
			fmt.Fprint(os.Stderr, usageText)
			return 2, errors.New("用法: zb ledger add-bug <标题>")
		}
		id, err := st.AddBug(pos[0], fSev, fFound, fStatus, fDetail)
		if err != nil {
			if backupRotateCommittedWarn(err) {
				return 0, nil // 写已提交仅备份轮转失败：告警后勿重试出口
			}
			return usageOrInternal(err), err
		}
		fmt.Printf("已开缺陷项 %s\n", id)
		return 0, nil
	case "update":
		pos := fs.Args()
		if len(pos) != 1 {
			fmt.Fprint(os.Stderr, usageText)
			return 2, errors.New("用法: zb ledger update <CODE> [--status S] …")
		}
		u := UpdateField{
			Title: fTitle, HasTitle: fTitle != "",
			Status: fStatus, HasStatus: fStatus != "",
			Source: fSource, HasSource: fSource != "",
			Deliverable: fDeliv, HasDeliv: fDeliv != "",
			Severity: fSev, HasSeverity: fSev != "",
			Found: fFound, HasFound: fFound != "",
			Detail: fDetail, HasDetail: fDetail != "",
		}
		changed, err := st.Update(pos[0], u, fSession)
		if err != nil {
			if backupRotateCommittedWarn(err) {
				return 0, nil // 写已提交仅备份轮转失败：告警后勿重试出口
			}
			return usageOrInternal(err), err
		}
		if changed {
			fmt.Printf("已更新 %s\n", strings.ToUpper(pos[0]))
		} else {
			fmt.Printf("no-op：%s 无变更（同状态合并）\n", strings.ToUpper(pos[0]))
		}
		return 0, nil
	case "note":
		pos := fs.Args()
		if len(pos) != 2 {
			fmt.Fprint(os.Stderr, usageText)
			return 2, errors.New("用法: zb ledger note <CODE> <文本>")
		}
		if err := st.Note(pos[0], pos[1], fSession); err != nil {
			if backupRotateCommittedWarn(err) {
				return 0, nil // 写已提交仅备份轮转失败：告警后勿重试出口
			}
			return usageOrInternal(err), err
		}
		fmt.Printf("已记 %s\n", strings.ToUpper(pos[0]))
		return 0, nil
	case "checkpoint":
		pos := fs.Args()
		if len(pos) == 0 {
			fmt.Fprint(os.Stderr, usageText)
			return 2, errors.New("用法: zb ledger checkpoint <叙事...>")
		}
		return cmdCheckpoint(st, fSession, strings.Join(pos, " "), os.Stdout)
	case "list":
		return cmdList(st, fKind, fStatus, fPending, os.Stdout)
	case "show":
		pos := fs.Args()
		if len(pos) != 1 {
			fmt.Fprint(os.Stderr, usageText)
			return 2, errors.New("用法: zb ledger show <CODE>")
		}
		return cmdShow(st, pos[0], os.Stdout)
	case "export":
		md, err := ExportSnapshot(st)
		if err != nil {
			return 1, err
		}
		if fOut == "" {
			fmt.Print(md)
			return 0, nil
		}
		if err := os.WriteFile(fOut, []byte(md), 0o644); err != nil {
			return 1, err
		}
		fmt.Printf("已导出 %s\n", fOut)
		return 0, nil
	case "sync-export":
		data, err := ExportSync(st)
		if err != nil {
			return 1, err
		}
		if fOut == "" {
			fmt.Print(data)
			return 0, nil
		}
		if err := os.WriteFile(fOut, []byte(data), 0o644); err != nil {
			return 1, err
		}
		fmt.Printf("已导出同步载体 %s\n", fOut)
		return 0, nil
	case "sync-apply":
		pos := fs.Args()
		if len(pos) != 1 {
			fmt.Fprint(os.Stderr, usageText)
			return 2, errors.New("用法: zb ledger sync-apply <载体文件>")
		}
		f, err := os.Open(pos[0])
		if err != nil {
			return 2, err
		}
		defer f.Close()
		stats, err := ApplySync(st, f)
		if err != nil {
			switch {
			case errors.Is(err, ErrSyncConflict):
				// 清单已随错误文本打印；人工裁决后重跑（事务已回滚零写入）。
				fmt.Fprintf(os.Stderr, "%v\n提示: 人工裁决（zb ledger update 手动合并）后重跑 sync-apply\n", err)
				return 3, nil
			case errors.Is(err, ErrLockTimeout):
				return 3, err
			case errors.Is(err, os.ErrInvalid):
				return 2, err
			}
			return usageOrInternal(err), err
		}
		fmt.Printf("同步完成: reqs 新%d 覆盖%d 跳过%d / bugs 新%d 覆盖%d 跳过%d / events 补%d 重复%d\n",
			stats.ReqsNew, stats.ReqsOver, stats.ReqsSkip,
			stats.BugsNew, stats.BugsOver, stats.BugsSkip,
			stats.EventsNew, stats.EventsDup)
		return 0, nil
	case "migrate":
		src := fSrc
		if src == "" {
			src = filepath.Join(root, "LEDGER.md")
		}
		detailDir := fDetailDir
		if detailDir == "" {
			detailDir = filepath.Join(root, "ledger")
		}
		res, err := Migrate(st, MigrateOpts{SrcPath: src, DetailDir: detailDir, DryRun: fDryRun})
		if err != nil {
			if fDryRun {
				// dry-run 的守卫失败也带出已解析计数。
				if res != nil {
					fmt.Printf("dry-run: reqs=%d bugs=%d progress=%d skipped=%d\n",
						res.Reqs, res.Bugs, res.Progress, len(res.Skipped))
				}
				return 2, err
			}
			return 2, err
		}
		for _, s := range res.Skipped {
			fmt.Printf("跳过: %s\n", s)
		}
		fmt.Printf("迁移%s: reqs=%d bugs=%d progress=%d skipped=%d archived=%d already=%v\n",
			map[bool]string{true: "(dry-run)", false: ""}[fDryRun],
			res.Reqs, res.Bugs, res.Progress, len(res.Skipped), len(res.Archived), res.Already)
		return 0, nil
	}
	// doctor/restore/projects 已在通用 Open 之前分派（坏库容面）。
	fmt.Fprint(os.Stderr, usageText)
	return 2, fmt.Errorf("子命令 %q 未实现", sub)
}

// backupRotateCommittedWarn add 类命令的备份轮转失败宽容出口：写事务已
// 提交（哨兵 ErrBackupRotateAfterCommit），数据已落库——重试=重复条目
// （Windows 杀软占 bak 文件的现实窗口），stderr 告警后以 0 退出；命中
// 返回 true。hook/其余调用方不走此出口，维持原错误语义自行呈现。
func backupRotateCommittedWarn(err error) bool {
	if !errors.Is(err, ErrBackupRotateAfterCommit) {
		return false
	}
	fmt.Fprintf(os.Stderr, "告警: %v（下次写自愈，勿重试——重试=重复条目）\n", err)
	return true
}

// usageOrInternal 校验类错误（os.ErrInvalid 包裹）映射 exit 2，其余 1。
func usageOrInternal(err error) int {
	if errors.Is(err, os.ErrInvalid) {
		return 2
	}
	return 1
}

// parseStatuses 状态过滤串 → slug 集（中文别名/大小写宽容）。
func parseStatuses(s string) ([]string, error) {
	if strings.TrimSpace(s) == "" {
		return nil, nil
	}
	var out []string
	for _, part := range strings.Split(s, ",") {
		st, ok := NormalizeStatus(part)
		if !ok {
			return nil, fmt.Errorf("%w: 状态 %q 非法", os.ErrInvalid, part)
		}
		out = append(out, st)
	}
	return out, nil
}

// cmdList 列表输出。
func cmdList(st *Store, kind, status string, pending bool, w io.Writer) (int, error) {
	statuses, err := parseStatuses(status)
	if err != nil {
		return usageOrInternal(err), err
	}
	if pending {
		statuses = []string{StatusTodo, StatusDoing, StatusFixing}
	}
	kind = strings.ToLower(kind)
	switch kind {
	case "req", "all":
		reqs, err := st.ListReqs(statuses)
		if err != nil {
			return 1, err
		}
		fmt.Fprintln(w, "需求（REQ）")
		if len(reqs) == 0 {
			fmt.Fprintln(w, "  （无）")
		}
		for _, r := range reqs {
			fmt.Fprintf(w, "  %s  [%s]  %s\n", r.ID, StatusLabel(r.Status), r.Title)
		}
	}
	switch kind {
	case "bug", "all":
		bugs, err := st.ListBugs(statuses)
		if err != nil {
			return 1, err
		}
		fmt.Fprintln(w, "缺陷（BUG）")
		if len(bugs) == 0 {
			fmt.Fprintln(w, "  （无）")
		}
		for _, b := range bugs {
			fmt.Fprintf(w, "  %s  [%s|%s]  %s\n", b.ID, b.Severity, StatusLabel(b.Status), b.Title)
		}
	}
	if kind != "req" && kind != "bug" && kind != "all" {
		return 2, fmt.Errorf("%w: kind=%q（req|bug|all）", os.ErrInvalid, kind)
	}
	return 0, nil
}

// cmdShow 条目详情+该条目事件流。
func cmdShow(st *Store, code string, w io.Writer) (int, error) {
	kind, id, ok := ParseID(code)
	if !ok {
		return 2, fmt.Errorf("%w: CODE=%q（形态 REQ-001/BUG-001）", os.ErrInvalid, code)
	}
	if kindIsBug(kind) {
		b, err := st.GetBug(id)
		if err != nil {
			return 1, err
		}
		if b == nil {
			return 2, fmt.Errorf("%w: %s 不存在", os.ErrInvalid, id)
		}
		fmt.Fprintf(w, "%s  [%s|%s]\n标题: %s\n发现: %s\n详情: %s\n创建: %s\n更新: %s\n",
			b.ID, b.Severity, StatusLabel(b.Status), b.Title, b.Found, b.Detail, b.CreatedAt, b.UpdatedAt)
	} else {
		r, err := st.GetReq(id)
		if err != nil {
			return 1, err
		}
		if r == nil {
			return 2, fmt.Errorf("%w: %s 不存在", os.ErrInvalid, id)
		}
		fmt.Fprintf(w, "%s  [%s]\n标题: %s\n来源: %s\n验收/交付物: %s\n详情: %s\n创建: %s\n更新: %s\n",
			r.ID, StatusLabel(r.Status), r.Title, r.Source, r.Deliverable, r.Detail, r.CreatedAt, r.UpdatedAt)
	}
	evs, err := st.Events(0, id)
	if err != nil {
		return 1, err
	}
	fmt.Fprintln(w, "事件:")
	for _, e := range evs {
		fmt.Fprintf(w, "  #%d %s %s src=%s %s\n", e.Seq, e.Ts, e.Kind, e.Source, e.Payload)
	}
	return 0, nil
}

// mdCell md 表格单元格转义：裸竖线破坏列结构（events 列既有逻辑抽出复用，
// reqs/bugs 文本列同口径）。
func mdCell(s string) string { return strings.ReplaceAll(s, "|", `\|`) }

// ExportSnapshot 导出 md 快照（需求表/缺陷表/进度事件，形态对齐 LEDGER.md）。
func ExportSnapshot(st *Store) (string, error) {
	var sb strings.Builder
	fmt.Fprintf(&sb, "# 项目台账（%s）\n\n", st.Root())
	fmt.Fprintf(&sb, "> 导出时间 %s；来源库 %s\n\n", time.Now().Format("2006-01-02 15:04"), st.Path())

	reqs, err := st.ListReqs(nil)
	if err != nil {
		return "", err
	}
	sb.WriteString("## 需求表\n\n| ID | 需求 | 来源 | 状态 | 验收/交付物 | 详情 |\n|---|---|---|---|---|---|\n")
	for _, r := range reqs {
		fmt.Fprintf(&sb, "| %s | %s | %s | %s | %s | %s |\n",
			r.ID, mdCell(r.Title), mdCell(r.Source), StatusLabel(r.Status), mdCell(r.Deliverable), mdCell(r.Detail))
	}
	bugs, err := st.ListBugs(nil)
	if err != nil {
		return "", err
	}
	sb.WriteString("\n## 缺陷表\n\n| ID | 缺陷 | 级别 | 发现 | 状态 | 详情 |\n|---|---|---|---|---|---|\n")
	for _, b := range bugs {
		fmt.Fprintf(&sb, "| %s | %s | %s | %s | %s | %s |\n",
			b.ID, mdCell(b.Title), mdCell(b.Severity), mdCell(b.Found), StatusLabel(b.Status), mdCell(b.Detail))
	}
	evs, err := st.Events(50, "")
	if err != nil {
		return "", err
	}
	sb.WriteString("\n## 进度（事件，最新在前 50）\n\n| seq | 时间 | 类别 | 条目 | 来源 | 说明 |\n|---|---|---|---|---|---|\n")
	for _, e := range evs {
		fmt.Fprintf(&sb, "| %d | %s | %s | %s | %s | %s |\n",
			e.Seq, e.Ts, e.Kind, e.ItemID, e.Source, mdCell(e.Payload))
	}
	return sb.String(), nil
}

// projectSummary projects 列表行（CLI 文本与 API 同源口径）。
type projectSummary struct {
	ID       string
	DBPath   string
	Root     string
	Orphan   bool
	ReqOpen  int
	BugOpen  int
	ReqTotal int
	BugTotal int
	// 追踪数据计数（schema v4/v5；旧库缺表时保持零值）
	TestTotal  int
	TestFail   int
	IntakeOpen int
	GateStatus string
	LastAct    string
	SchemaBad  bool
	ErrText    string // fail-soft：单库打不开时的占位错误
}

// ScanProjects 扫数据根台账目录（裁决 11：惰性 ro 短开+fail-soft 单库
// error 占位；meta 路径不存在者标孤儿）。projects CLI 与 /api/ledger/projects
// 共用；orphan 判定=库内 project_root 路径不存在。
func ScanProjects(dataDir string) ([]projectSummary, error) {
	dir := Dir(dataDir)
	ents, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []projectSummary
	for _, e := range ents {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".db") {
			continue
		}
		p := filepath.Join(dir, e.Name())
		sum := projectSummary{ID: strings.TrimSuffix(e.Name(), ".db"), DBPath: p}
		func() {
			defer func() {
				if r := recover(); r != nil {
					sum.ErrText = fmt.Sprintf("读库 panic: %v", r)
					sum.SchemaBad = true
				}
			}()
			db, err := OpenReadOnly(p)
			if err != nil {
				sum.ErrText = err.Error()
				sum.SchemaBad = true
				return
			}
			defer db.Close()
			var root string
			if err := db.QueryRow(`SELECT value FROM meta WHERE key='project_root'`).Scan(&root); err != nil {
				sum.ErrText = "meta.project_root 不可读: " + err.Error()
				sum.SchemaBad = true
				return
			}
			sum.Root = root
			_, osterr := os.Stat(root)
			sum.Orphan = osterr != nil
			if err := db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(CASE WHEN status IN ('todo','doing','fixing') THEN 1 ELSE 0 END),0) FROM reqs`).Scan(&sum.ReqTotal, &sum.ReqOpen); err != nil {
				sum.ErrText = "reqs 计数失败: " + err.Error()
				sum.SchemaBad = true
				return
			}
			if err := db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(CASE WHEN status IN ('todo','doing','fixing') THEN 1 ELSE 0 END),0) FROM bugs`).Scan(&sum.BugTotal, &sum.BugOpen); err != nil {
				sum.ErrText = "bugs 计数失败: " + err.Error()
				sum.SchemaBad = true
				return
			}
			// 追踪数据计数（旧库缺表静默跳过，不影响项目行）
			if err := db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(CASE WHEN status='fail' THEN 1 ELSE 0 END),0) FROM testcases`).Scan(&sum.TestTotal, &sum.TestFail); err != nil {
				sum.TestTotal, sum.TestFail = 0, 0
			}
			if err := db.QueryRow(`SELECT COUNT(*) FROM trace_intakes WHERE status='open'`).Scan(&sum.IntakeOpen); err != nil {
				sum.IntakeOpen = 0
			}
			var gateRaw sql.NullString
			if err := db.QueryRow(`SELECT value FROM meta WHERE key='trace_gate'`).Scan(&gateRaw); err == nil && gateRaw.Valid && gateRaw.String != "" {
				var g TraceGateState
				if json.Unmarshal([]byte(gateRaw.String), &g) == nil {
					sum.GateStatus = g.Status
				}
			}
			var last sql.NullString
			if err := db.QueryRow(`SELECT MAX(ts) FROM events`).Scan(&last); err == nil {
				sum.LastAct = last.String
			}
		}()
		out = append(out, sum)
	}
	return out, nil
}

// cmdProjects projects 子命令输出。
func cmdProjects(dataDir string, w io.Writer) (int, error) {
	sums, err := ScanProjects(dataDir)
	if err != nil {
		return 1, err
	}
	if len(sums) == 0 {
		fmt.Fprintln(w, "（数据根下暂无台账库）")
		return 0, nil
	}
	for _, s := range sums {
		line := fmt.Sprintf("%s  未决需求=%d 未决缺陷=%d 总需求=%d 总缺陷=%d",
			s.ID, s.ReqOpen, s.BugOpen, s.ReqTotal, s.BugTotal)
		if s.LastAct != "" {
			line += " 最近活动=" + s.LastAct
		}
		if s.Root != "" {
			line += "\n    根=" + s.Root
		}
		if s.Orphan {
			line += " [孤儿：路径不存在]"
		}
		if s.ErrText != "" {
			line += "\n    [错误占位] " + s.ErrText
		}
		fmt.Fprintln(w, line)
	}
	return 0, nil
}
