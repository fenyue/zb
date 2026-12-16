// guard_workflow.go：三拦截器（dispatch-check/plan-check/diff-check，
// 2026-11-03 全流程节点强化）的 cmd 壳侧 IO 辅助。guard 包零 IO 毫秒级
// 不变量（guard.go:1-4）——os.Stat/exec git/读计划与模板文件全部在本层
// 完成后把文本/布尔结论传给 guard 包纯函数；fail-open 边界：git 缺失/
// 超时/计划文件读不出/统计错误一律放行，「明确缺项/明确超集」类才 deny。

package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"zb/internal/guard"
	"zb/internal/query"
	"zb/internal/store"
	"zb/internal/templates"
)

// gitDiffTimeout git diff --cached 的硬超时：hook 每工具调用起进程，diff
// 慢于阈值宁可放行（fail-open）不可拖死会话。
const gitDiffTimeout = 500 * time.Millisecond

// dispatchCheckShell Agent 派发判定壳：逐一 stat 引用文件（相对 cwd 与
// projectRoot 各试一次）后调 guard.CheckDispatch 纯函数聚合违例；
// denied=true 时 reason 为聚合 deny 文案。
func dispatchCheckShell(prompt, subagentType, cwd, projectRoot string) (reason string, denied bool) {
	refs := guard.ExtractDispatchRefs(prompt)
	exists := make(map[string]bool, len(refs))
	type missRef struct{ text, path string }
	var missing []missRef
	for _, r := range refs {
		ok := dispatchRefExists(r.Path, cwd, projectRoot)
		exists[r.Text] = ok
		if !ok {
			missing = append(missing, missRef{r.Text, r.Path})
		}
	}
	if len(missing) > 0 {
		// stat 全败回退：git 文件清单按 basename 检索（12-06 审计：被拒锚点
		// 95% 文件实际在项目子目录/同名多处——存在性校验只管「在不在」，
		// 位置真伪由 reviewer 兜底，任务书口径）。git 不可用/超时返回空集
		// → 维持原判 fail-closed，不因回退引入新放行。
		names := gitTrackedBasenames(cwd)
		for _, m := range missing {
			if _, hit := names[filepath.Base(m.path)]; hit {
				exists[m.text] = true
			}
		}
	}
	bad := guard.CheckDispatch(guard.DispatchInput{
		Prompt:       prompt,
		SubagentType: subagentType,
		RefExists:    exists,
	})
	if len(bad) == 0 {
		return "", false
	}
	return guard.DispatchDenyReason(bad), true
}

// dispatchRefExists 引用文件存在性核验：绝对路径直接 stat；相对路径相对
// cwd 与 projectRoot 各试一次（prompt 锚点两种写法都合法）。stat 成功即
// 存在（不校验行号内容——锚点真伪由 reviewer 兜底，任务书口径）。
func dispatchRefExists(refPath, cwd, projectRoot string) bool {
	cands := []string{refPath}
	if !filepath.IsAbs(refPath) {
		for _, base := range []string{cwd, projectRoot} {
			if strings.TrimSpace(base) == "" {
				continue
			}
			cands = append(cands, filepath.Join(base, refPath))
		}
	}
	for _, c := range cands {
		if _, err := os.Stat(c); err == nil {
			return true
		}
	}
	return false
}

// gitTrackedBasenames 一次 git ls-files（含未跟踪非忽略文件）取全项目
// 文件名集合；非 git 目录/起进程失败/超 500ms（沿用 gitDiffTimeout 预算
// ——hook 同步路径，宁可维持原判不可拖慢派发）返回 nil。
func gitTrackedBasenames(dir string) map[string]struct{} {
	if strings.TrimSpace(dir) == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), gitDiffTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "ls-files", "--cached", "--others", "--exclude-standard")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return nil
	}
	names := make(map[string]struct{})
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		names[filepath.Base(line)] = struct{}{}
	}
	return names
}

// planCheckTemplatePath 项目计划模板路径（骨架回传来源；读不到给要点指引）。
func planCheckTemplatePath(projectRoot string) string {
	return filepath.Join(projectRoot, "task", "_TEMPLATE.md")
}

// planCheckShell 计划文件新建判定壳：Write + <root>/task/*.md + 盘上不
// 存在（新建）时校验内容必备节；Edit 与已存在文件在调用方分流处天然不进
// 本函数。相对路径以钩子载荷 cwd 为基准解析成绝对路径（cwd 缺失/在项目
// 外退回 projectRoot）；模板骨架读盘失败 → 内置骨架 + 「未初始化」指引，
// 盘上旧版模板（缺真正的需求点/功能验收节）→ 内置骨架 + --force 更新提示
// （fail-open 方向仅限 IO 异常；「明确缺项」仍 fail-closed 拦截）。
func planCheckShell(filePath, content, projectRoot, cwd string) (reason string, denied bool) {
	if !filepath.IsAbs(filePath) {
		base := projectRoot
		if planCwdInsideProject(cwd, projectRoot) {
			base = cwd
		}
		filePath = filepath.Join(base, filePath)
	}
	if !guard.IsPlanFilePath(filePath, projectRoot) {
		return "", false
	}
	if _, err := os.Stat(filePath); !os.IsNotExist(err) {
		return "", false // 已存在=改写放行；stat 权限类错误 fail-open 放行
	}
	missing := guard.CheckPlanFile(filePath, content)
	if len(missing) == 0 {
		return "", false
	}
	tpl := planCheckTemplatePath(projectRoot)
	state := guard.PlanTemplateUninitialized
	var skeleton []byte
	if b, err := os.ReadFile(tpl); err == nil {
		if guard.IsLegacyPlanTemplate(string(b)) {
			state = guard.PlanTemplateLegacy
			skeleton = []byte(templates.MustGet("plan"))
		} else {
			state = guard.PlanTemplateDisk
			skeleton = b
		}
	} else {
		// 项目模板未初始化（新项目/Mac 常见）：用 exe 内置模板兜底，deny 文案
		// 不再只给要点指引，模型也不必为「模板在哪」空转一轮（2026-11-29
		// 骨架单源化，internal/templates/assets/plan.md）。
		skeleton = []byte(templates.MustGet("plan"))
	}
	return guard.PlanDenyReason(filePath, content, missing, string(skeleton), tpl, state), true
}

// planCwdInsideProject 报告钩子载荷 cwd 是否落在项目根内（等于项目根或
// 子目录）；cwd 缺失/非绝对路径/在项目外返回 false，调用方退回项目根。
// 两边都先去掉 \\?\ 扩展长度前缀，否则同一目录的两种写法比不相等。
func planCwdInsideProject(cwd, projectRoot string) bool {
	cwd = guard.StripPlanPathExtPrefix(cwd)
	projectRoot = guard.StripPlanPathExtPrefix(projectRoot)
	if strings.TrimSpace(cwd) == "" || strings.TrimSpace(projectRoot) == "" || !filepath.IsAbs(cwd) {
		return false
	}
	rootAbs, err := filepath.Abs(projectRoot)
	if err != nil {
		return false
	}
	cwdAbs, err := filepath.Abs(cwd)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(rootAbs, cwdAbs)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// latestPlanFile task 目录下 mtime 最新的计划文件（排除 _ 开头——模板/
// 归档类不作为 diff-check 清单源）；目录不可读/无 .md → 空串（放行）。
func latestPlanFile(taskDir string) string {
	entries, err := os.ReadDir(taskDir)
	if err != nil {
		return ""
	}
	best, bestT := "", time.Time{}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".md") || strings.HasPrefix(e.Name(), "_") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		if best == "" || info.ModTime().After(bestT) {
			best = filepath.Join(taskDir, e.Name())
			bestT = info.ModTime()
		}
	}
	return best
}

// gitDiffStaged 返回 staged 文件清单（git 相对路径归一正斜杠）。ok=false
// =git 缺失/超时/非 git 环境（fail-open 放行）；ok=true 且 files 空=无
// staged（commit 无内容，放行）。core.quotepath 引号转义形态（非 ASCII
// 文件名）不可靠解析 → 跳过该文件（视同未 staged，多放行少误拦）。
func gitDiffStaged(projectRoot string) (files []string, ok bool) {
	ctx, cancel := context.WithTimeout(context.Background(), gitDiffTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "-C", projectRoot, "diff", "--cached", "--name-only")
	out, err := cmd.Output()
	if err != nil {
		return nil, false
	}
	for _, ln := range strings.Split(string(out), "\n") {
		ln = strings.TrimSpace(ln)
		if ln == "" {
			continue
		}
		if strings.HasPrefix(ln, `"`) {
			continue // quotepath 转义形态：不可靠解析，按未 staged 放行
		}
		files = append(files, filepath.ToSlash(ln))
	}
	return files, true
}

// gitPendingAddFiles 预演 git add / commit -a 执行后的工作区面：按 add 的
// 路径范围跑 status --porcelain -z（只读，不改索引），把「将被纳入索引」
// 的文件并入 staged。ok=false=git 失败/超时（调用方放行）。untrackedOnly
// 用于 add 仅 -u 的形态：未跟踪文件不会被暂存，须剔除 `??` 条目。
func gitPendingAddFiles(root string, specs []guard.GitAddSpec) (files []string, ok bool) {
	var paths []string
	all, update := false, false
	for _, s := range specs {
		all = all || s.All
		update = update || s.Update
		paths = append(paths, s.Paths...)
	}
	if all {
		paths = nil // -A：全仓库，不加路径限制
	}
	ctx, cancel := context.WithTimeout(context.Background(), gitDiffTimeout)
	defer cancel()
	args := []string{"-C", root, "status", "--porcelain", "-z", "-uall"}
	if len(paths) > 0 {
		args = append(args, "--")
		args = append(args, paths...)
	}
	out, err := exec.CommandContext(ctx, "git", args...).Output()
	if err != nil {
		return nil, false
	}
	chunks := strings.Split(string(out), "\x00")
	for i := 0; i < len(chunks); i++ {
		c := chunks[i]
		if len(c) < 4 {
			continue
		}
		st, p := c[:2], c[3:]
		if st[0] == 'R' || st[0] == 'C' {
			i++ // rename/copy：-z 下紧跟一条原路径，跳过防多列误拦
		}
		if st == "??" && update && !all {
			continue // 仅 add -u：未跟踪文件不会被暂存
		}
		files = append(files, filepath.ToSlash(p))
	}
	return files, true
}

// mergeUnique 合并两组路径（保留原顺序去重，归一正斜杠）。
func mergeUnique(a, b []string) []string {
	seen := make(map[string]bool, len(a)+len(b))
	out := make([]string, 0, len(a)+len(b))
	for _, list := range [][]string{a, b} {
		for _, f := range list {
			f = filepath.ToSlash(f)
			if f == "" || seen[f] {
				continue
			}
			seen[f] = true
			out = append(out, f)
		}
	}
	return out
}

// diffCheckShell git commit 门禁壳：命令是 git commit 时取最新计划文件
// 的「预期改动文件」清单 × staged 比对。无 commit 子命令/无计划文件/计划
// 无清单/git 不可核验 → 全放行（fail-open）；明确超集才 deny。
// 复合命令 `git add ... && git commit`（2026-11-19 修复）：hook 在命令执行
// 前运行，此时索引还是上一次的旧快照——必须先用 ExtractGitAddSpecs/
// ExtractGitCommitAll 预演 add 后的面（cd 目标为绝对路径时以其为 -C 根），
// 否则拒绝列表与真实待提交文件不符，模型拿到错误反馈无法修复（Mac 0-def
// 实证流程卡死）。预演失败一律放行：旧快照不可信时继续拦截只会误拦。
func diffCheckShell(command, projectRoot string) (reason string, denied bool) {
	if !guard.IsGitCommitCmd(command) {
		return "", false
	}
	planPath := latestPlanFile(filepath.Join(projectRoot, "task"))
	if planPath == "" {
		return "", false
	}
	b, err := os.ReadFile(planPath)
	if err != nil {
		return "", false
	}
	allowed := guard.ParsePlanExpectedFiles(string(b))
	if len(allowed) == 0 {
		return "", false
	}
	root := projectRoot
	if dir, found, ok := guard.ExtractCDDir(command); found {
		if !ok {
			return "", false // cd 目标不可静态解析：不预演，放行
		}
		if rel, err := filepath.Rel(projectRoot, dir); err != nil || rel == ".." ||
			strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return "", false // cd 逃出项目根：参照系不明，放行
		}
		root = dir
	}
	staged, ok := gitDiffStaged(root)
	if !ok {
		return "", false
	}
	specs, parsed := guard.ExtractGitAddSpecs(command)
	if !parsed {
		return "", false // 交互式 add：索引快照不可信，放行
	}
	if guard.ExtractGitCommitAll(command) {
		specs = append(specs, guard.GitAddSpec{Update: true})
	}
	if len(specs) > 0 {
		pending, ok := gitPendingAddFiles(root, specs)
		if !ok {
			return "", false
		}
		staged = mergeUnique(staged, pending)
	}
	extra := guard.DiffExtraFiles(staged, allowed, guard.ExtractCommitMessage(command))
	if len(extra) == 0 {
		return "", false
	}
	return guard.DiffDenyReason(extra, planPath), true
}

// reviewerDiffFiles reviewer 弹夹的 diff 文件清单：优先未提交面（git diff
// HEAD），输出空（改动已全部提交）退 HEAD~1..HEAD。git 缺失/超时/非 git 仓
// （HEAD 不存在）→ ok=false fail-open 放行。与 gitDiffStaged 语义不同（那是
// --cached 只看 staged，commit 门禁用），独立函数不共用。quotepath 引号转义
// 行不可靠解析 → 跳过该文件（同 gitDiffStaged 口径，多放行少误拦）。
func reviewerDiffFiles(projectRoot string) (files []string, ok bool) {
	specs := [][]string{{"diff", "--name-only", "HEAD"}, {"diff", "--name-only", "HEAD~1", "HEAD"}}
	for _, spec := range specs {
		ctx, cancel := context.WithTimeout(context.Background(), gitDiffTimeout)
		out, err := exec.CommandContext(ctx, "git", append([]string{"-C", projectRoot}, spec...)...).Output()
		cancel()
		if err != nil {
			// 首段失败=非 git 仓/空仓（HEAD 不存在）/超时：fallback 同样不可
			// 靠，直接放行；次段失败=仅 1 个 commit 且无未提交改动，放行。
			return nil, false
		}
		for _, ln := range strings.Split(string(out), "\n") {
			ln = strings.TrimSpace(ln)
			if ln == "" || strings.HasPrefix(ln, `"`) {
				continue
			}
			files = append(files, filepath.ToSlash(ln))
		}
		if len(files) > 0 {
			return files, true
		}
	}
	return nil, true // 两段全空=无改动可查，无命中放行
}

// reviewerMagShell reviewer 弹夹壳（R-reviewer-mag，批次 5）：diff 文件取
// basename 查 lessons 库 → 命中且派发 prompt 未附相关教训 → deny 文案。
// dbDir=guardRun 的 --data（zkb-index.db 所在目录，store.Open 直接可用）。
// fail-open 边界：无短名关键词/库打不开/查询失败/零命中一律放行；「命中且
// 未附」才 deny（明确缺项，fail-closed）。
func reviewerMagShell(dbDir, projectRoot, prompt string) (reason string, denied bool) {
	files, ok := reviewerDiffFiles(projectRoot)
	if !ok {
		return "", false
	}
	// 查询词=basename 去扩展名；<4 rune 的短名（db.go→db）检索面太宽易误
	// 命中泛滥，跳过该文件（任务书口径）。
	seenKw := map[string]bool{}
	var kws []string
	for _, f := range files {
		base := filepath.Base(f)
		if i := strings.LastIndex(base, "."); i > 0 {
			base = base[:i]
		}
		if utf8.RuneCountInString(base) < 4 || seenKw[base] {
			continue
		}
		seenKw[base] = true
		kws = append(kws, base)
	}
	if len(kws) == 0 {
		return "", false
	}
	s, err := store.Open(dbDir)
	if err != nil {
		return "", false // 库打不开（缺库/权限/损坏）fail-open 放行
	}
	defer s.Close()
	handles, err := s.HandleMap()
	if err != nil {
		return "", false
	}
	seenEntry := map[string]bool{}
	var refKeys, entryLines []string
	for _, kw := range kws {
		entries, err := query.Search(s, store.KindLesson, kw)
		if err != nil {
			return "", false // 单关键词查询失败即整体放行（宁可少拦不卡流程）
		}
		for i, e := range entries {
			if i >= 3 {
				break // 每文件前 3 条（任务书口径，防文案膨胀）
			}
			if seenEntry[e.EntryID] {
				continue // 跨文件去重（按 entry id）
			}
			seenEntry[e.EntryID] = true
			h := handles[e.EntryID]
			if h == "" {
				h = e.EntryID // HandleMap 兜底缺键（理论不可达，防文案空句柄）
			}
			refKeys = append(refKeys, guard.MagRefKeys(h, e.Title)...)
			entryLines = append(entryLines, guard.MagEntryLine(h, e.Title))
		}
	}
	if len(entryLines) == 0 {
		return "", false
	}
	if guard.HasLessonRefs(prompt, refKeys) {
		return "", false // prompt 已自觉附上（句柄或标题前缀任一）
	}
	return guard.MagDenyReason(entryLines), true
}
