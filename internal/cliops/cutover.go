// cutover.go：zb cutover / cutover --rollback —— 旧 md 机制（~/.zcode/lessons/
// + ~/.zcode/knowledge/ + AGENTS.md 两节）切换为 zb 服务化。
// 三重防（计划约束 2）：①库健康（计数基线+entry↔content↔hash 内联对账）
// ②install 状态（hook+MCP 均指向本 exe）③--yes 显式确认（缺省 dry-run
// 零写入）。可逆性（领域致命项 5）：改写前字节级快照；旧目录 mv 归档非 rm；
// 任一步失败逆序回滚已做步骤；cutover --rollback 完整还原；幂等可重跑。
package cliops

import (
	"archive/zip"
	"bytes"
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"zb/internal/store"
)

// cutoverSectionLines 生成 AGENTS.md 两节替换后的新节（定稿文案，逐字使用；
// 行尾接 detectEOL 检测的原文件风格，真实文件全 CRLF）。projRoot 运行时
// 注入：AGENTS.md 两机共用，硬编码盘符路径在 Mac 端失真（终验 P1-4）——
// 以 exe 所在目录为该机的 zb 项目根。双引号字符串：文案含反引号，不能用
// 原始字面量。
func cutoverSectionLines(projRoot string) []string {
	return []string{
		"# 防重复犯错与知识库（zkb 服务化）",
		"- 错误集/知识库已迁入 zb（双 SQLite+changelog.jsonl，项目根 " + projRoot + "）：会话启动由 SessionStart hook 自动注入 lessons（profile 取项目 AGENTS.md 的 zb-profile 注释标签（注释内列分片名，如 cpp windows），缺省 general）；按需查询走 MCP 工具 lessons_query / knowledge_query 或 CLI `zb query`。",
		"- 收尾落盘：命中教训 `zb bump <分片> <编号>`；新教训 `zb add <分片> <日期> <摘要> <根因> <正确模式>`（分片=general/cpp/windows/toolchain/zcode/experiment）。每日 zb analyze 自动聚错聚候选，`zb ui` 浏览器人审入库；用量/排障/效能数据同样 `zb ui` 查看（零 token）。",
		"- 未验证的调研结论不入库；环境改动型测试零真实环境纪律不变。",
	}
}

// projectRootOf 由 exe 绝对路径推出项目根（所在目录），统一正斜杠——
// 写进两机共用的 AGENTS.md，Windows 反斜杠在 md 中既不美观也易被当转义。
func projectRootOf(exePath string) string {
	return filepath.ToSlash(filepath.Dir(exePath))
}

// cutoverSectionTitle 用于幂等判定（AGENTS.md 已含该标题=已改写）。
const cutoverSectionTitle = "# 防重复犯错与知识库（zkb 服务化）"

// 旧两节标题前缀：按标题行前缀精确定位（不硬编码行号——真实文件与测试
// fixture 行号可能不同；前缀带全角括号区分新旧节标题）。
const (
	oldLessonsHeadingPrefix   = "# 防重复犯错（lessons"
	oldKnowledgeHeadingPrefix = "# 跨项目知识库"
)

// 库计数基线：lessons 66 + knowledge 5（2026-09-10 迁移基线；允许增长，
// 总数 ≥71）。
const (
	cutoverMinLessons   = 66
	cutoverMinKnowledge = 5
	cutoverMinTotal     = 71
)

func agentsMDPath(home string) string    { return filepath.Join(home, ".zcode", "AGENTS.md") }
func cutoverLastPath(home string) string { return filepath.Join(home, ".zcode", ".zkb-cutover-last") }

func cutoverArchiveDir(home, ts string) string {
	return filepath.Join(home, ".zcode", "archive-pre-zkb", ts)
}

func cutoverSnapshotPath(home, ts string) string {
	return filepath.Join(home, ".zcode", fmt.Sprintf("AGENTS.md.pre-zkb-%s", ts))
}

func cutoverZipPath(home, ts string) string {
	return filepath.Join(home, ".zcode", fmt.Sprintf("lessons-knowledge-backup-zkb-%s.zip", ts))
}

// CutoverOptions 是 zb cutover 的入参（Now 注入供测试固定时间戳）。
type CutoverOptions struct {
	Home    string
	DataDir string
	ExePath string
	Yes     bool
	Now     time.Time
}

// CutoverReport 汇总一次 cutover 的结果（Lines 供 CLI 打印）。
type CutoverReport struct {
	DryRun           bool
	Idempotent       bool
	Timestamp        string
	AgentsPath       string
	Snapshot         string
	ZipPath          string
	MD5Path          string
	ArchiveDir       string
	LastMark         string
	LessonEntries    int
	KnowledgeEntries int
}

func (r *CutoverReport) Lines() []string {
	if r.Idempotent {
		return []string{"已 cutover 过（新节已存在且旧目录已归档），幂等跳过。"}
	}
	if r.DryRun {
		return []string{
			fmt.Sprintf("[dry-run] 缺 --yes，未改动任何文件。预检通过：库 lessons=%d knowledge=%d，hook/MCP 均指向本 exe。",
				r.LessonEntries, r.KnowledgeEntries),
			"将执行:",
			"  1. 快照 " + r.Snapshot,
			"  2. 打包 " + r.ZipPath + "（+ .md5 清单）",
			"  3. 改写 " + r.AgentsPath + "（两节 → zkb 服务化新节，行尾保持原文件风格）",
			"  4. 归档 ~/.zcode/lessons 与 ~/.zcode/knowledge → " + r.ArchiveDir,
			"  5. 写标记 " + r.LastMark,
			"确认执行: zb cutover --yes",
		}
	}
	return []string{
		"① 快照: " + r.Snapshot,
		"② 打包: " + r.ZipPath + "（md5 清单 " + r.MD5Path + "）",
		"③ 改写: " + r.AgentsPath + "（防重复犯错/跨项目知识库 两节 → zkb 服务化新节）",
		"④ 归档: " + r.ArchiveDir,
		"⑤ 标记: " + r.LastMark + "（rollback 依赖）",
		"完成。重启 ZCode 生效（hook 注入与 MCP 走 zb 新机制）。",
		"如需撤销: zb cutover --rollback",
	}
}

// Cutover 执行切换。预检任一失败即拒（零改动）；dry-run 只打印计划；
// 执行序快照→打包→改写→归档→标记，任一步失败逆序回滚已做步骤并报错。
func Cutover(opts CutoverOptions) (*CutoverReport, error) {
	ts := opts.Now.Format("20060102-150405")
	rep := &CutoverReport{
		Timestamp: ts, AgentsPath: agentsMDPath(opts.Home),
		Snapshot: cutoverSnapshotPath(opts.Home, ts), ZipPath: cutoverZipPath(opts.Home, ts),
		MD5Path: cutoverZipPath(opts.Home, ts) + ".md5", ArchiveDir: cutoverArchiveDir(opts.Home, ts),
		LastMark: cutoverLastPath(opts.Home),
	}

	raw, err := os.ReadFile(rep.AgentsPath)
	if err != nil {
		return rep, fmt.Errorf("读 AGENTS.md: %w", err)
	}
	lessonsDir := filepath.Join(opts.Home, ".zcode", "lessons")
	knowledgeDir := filepath.Join(opts.Home, ".zcode", "knowledge")
	_, lerr := os.Stat(lessonsDir)
	_, kerr := os.Stat(knowledgeDir)
	oldDirsExist := lerr == nil && kerr == nil
	hasNew := bytes.Contains(raw, []byte(cutoverSectionTitle))

	switch {
	case hasNew && oldDirsExist:
		return rep, fmt.Errorf("状态不一致：AGENTS.md 已含新节但旧目录仍在（先 zb cutover --rollback 归位后再试）")
	case hasNew && !oldDirsExist:
		rep.Idempotent = true
		return rep, nil
	case !hasNew && !oldDirsExist:
		return rep, fmt.Errorf("状态不一致：%s 与 %s 均不存在且 AGENTS.md 无新节（请人工检查 ~/.zcode/archive-pre-zkb/）",
			lessonsDir, knowledgeDir)
	}

	// 预检 1：库健康（计数基线 + entry↔content↔hash 内联对账）。
	lessonN, kbN, err := cutoverStoreHealth(opts.DataDir)
	if err != nil {
		return rep, err
	}
	rep.LessonEntries, rep.KnowledgeEntries = lessonN, kbN

	// 预检 2：install 状态（hook+MCP 均指向本 exe）。
	cfg, _, err := loadConfig(ConfigPath(opts.Home))
	if err != nil {
		return rep, fmt.Errorf("预检 install 状态: %w", err)
	}
	if !HookRegistered(cfg, opts.ExePath) || !MCPRegistered(cfg, opts.ExePath) {
		return rep, fmt.Errorf("预检失败: config.json 的 hook/MCP 未均指向本 exe %s（先 zb install）", opts.ExePath)
	}

	// 预检 3：两节可定位且结构无漂移（dry-run 也校验，避免带病打印计划）。
	newBytes, err := rewriteAgentsMD(raw, projectRootOf(opts.ExePath))
	if err != nil {
		return rep, err
	}

	if !opts.Yes {
		rep.DryRun = true
		return rep, nil
	}

	// 执行序：每步成功才推进；失败逆序回滚已做步骤（undo 错误聚合上报）。
	orig := append([]byte(nil), raw...)
	var undos []func() error
	exec := func(step string, do, undo func() error) error {
		if err := do(); err != nil {
			var rbErrs []string
			for i := len(undos) - 1; i >= 0; i-- {
				if uerr := undos[i](); uerr != nil {
					rbErrs = append(rbErrs, uerr.Error())
				}
			}
			msg := fmt.Sprintf("cutover 第 %d 步（%s）失败: %v", len(undos)+1, step, err)
			if len(rbErrs) > 0 {
				msg += "；回滚残留: " + strings.Join(rbErrs, "; ")
			}
			return fmt.Errorf("%s", msg)
		}
		undos = append(undos, undo)
		return nil
	}

	if err := exec("AGENTS.md 快照",
		func() error { return copyFile(rep.AgentsPath, rep.Snapshot) },
		func() error { return os.Remove(rep.Snapshot) }); err != nil {
		return rep, err
	}
	if err := exec("zip 打包",
		func() error { return zipBackup(rep.ZipPath, lessonsDir, knowledgeDir) },
		func() error { return removeFiles(rep.ZipPath, rep.MD5Path) }); err != nil {
		return rep, err
	}
	if err := exec("AGENTS.md 改写",
		func() error { return atomicWrite(rep.AgentsPath, newBytes) },
		func() error { return atomicWrite(rep.AgentsPath, orig) }); err != nil {
		return rep, err
	}
	if err := exec("归档 lessons",
		func() error { return moveDir(lessonsDir, filepath.Join(rep.ArchiveDir, "lessons")) },
		func() error { return moveDir(filepath.Join(rep.ArchiveDir, "lessons"), lessonsDir) }); err != nil {
		return rep, err
	}
	if err := exec("归档 knowledge",
		func() error { return moveDir(knowledgeDir, filepath.Join(rep.ArchiveDir, "knowledge")) },
		func() error { return moveDir(filepath.Join(rep.ArchiveDir, "knowledge"), knowledgeDir) }); err != nil {
		return rep, err
	}
	if err := exec("写 cutover 标记",
		func() error { return os.WriteFile(rep.LastMark, []byte(ts+"\n"), 0o644) },
		func() error { return os.Remove(rep.LastMark) }); err != nil {
		return rep, err
	}
	return rep, nil
}

// RollbackReport 汇总一次 rollback 的动作。
type RollbackReport struct {
	Timestamp    string
	AgentsPath   string
	Snapshot     string
	Restored     []string // 移回原位的目录名
	LastMarkPath string
}

func (r *RollbackReport) Lines() []string {
	out := []string{
		fmt.Sprintf("AGENTS.md 已还原（字节级）: %s ← 快照 %s", r.AgentsPath, r.Snapshot),
	}
	for _, name := range r.Restored {
		out = append(out, fmt.Sprintf("目录就位: ~/.zcode/%s ← archive-pre-zkb/%s/%s（已在位则幂等跳过）", name, r.Timestamp, name))
	}
	out = append(out, "已删 cutover 标记: "+r.LastMarkPath)
	out = append(out, "备份 zip 与快照文件留档未删；hook/MCP 注册未动（回滚内容不回滚机制）。重启 ZCode 生效。")
	return out
}

// Rollback 还原最近一次 cutover：读 .zkb-cutover-last 时间戳 → 快照字节级
// 还原 AGENTS.md → archive/<ts>/ 两目录移回原位 → 删标记。
func Rollback(home string) (*RollbackReport, error) {
	mark := cutoverLastPath(home)
	raw, err := os.ReadFile(mark)
	if os.IsNotExist(err) {
		return nil, fmt.Errorf("未找到 cutover 记录 %s（无 cutover 可回滚）", mark)
	}
	if err != nil {
		return nil, err
	}
	ts := strings.TrimSpace(string(raw))
	rep := &RollbackReport{
		Timestamp: ts, AgentsPath: agentsMDPath(home),
		Snapshot: cutoverSnapshotPath(home, ts), LastMarkPath: mark,
	}
	snap, err := os.ReadFile(rep.Snapshot)
	if err != nil {
		return nil, fmt.Errorf("读快照 %s: %w", rep.Snapshot, err)
	}
	if err := atomicWrite(rep.AgentsPath, snap); err != nil {
		return nil, fmt.Errorf("还原 AGENTS.md: %w", err)
	}
	for _, name := range []string{"lessons", "knowledge"} {
		src := filepath.Join(cutoverArchiveDir(home, ts), name)
		dst := filepath.Join(home, ".zcode", name)
		_, srcErr := os.Stat(src)
		_, dstErr := os.Stat(dst)
		switch {
		case os.IsNotExist(srcErr) && dstErr == nil:
			// 幂等：上次 rollback 已把本目录移回（标记因中途失败未删）——
			// 目标在位且归档已空即视为已归位成功，不报错。
			rep.Restored = append(rep.Restored, name)
			continue
		case os.IsNotExist(srcErr):
			return rep, fmt.Errorf("归档与原位均无目录 %s（AGENTS.md 已还原，人工核对 archive-pre-zkb/%s）", name, ts)
		case srcErr != nil:
			return rep, fmt.Errorf("读归档目录 %s: %w", src, srcErr)
		}
		if err := moveDir(src, dst); err != nil { // 两边都在=状态不一致，moveDir fail-closed 拒合并
			return rep, fmt.Errorf("目录 %s 归位失败: %w", name, err)
		}
		rep.Restored = append(rep.Restored, name)
	}
	if err := os.Remove(mark); err != nil {
		return rep, fmt.Errorf("删 cutover 标记: %w", err)
	}
	// 时戳目录已空则一并清理（zip/快照留档不动）。
	if entries, rerr := os.ReadDir(cutoverArchiveDir(home, ts)); rerr == nil && len(entries) == 0 {
		os.Remove(cutoverArchiveDir(home, ts)) //nolint:errcheck // 清理失败不影响回滚结果
	}
	return rep, nil
}

// cutoverStoreHealth 预检 1：库存在 + 计数达基线 + 内联轻量对账
// （双库行数守恒 + 逐条正文 sha256↔content_hash）。
func cutoverStoreHealth(dataDir string) (lessonN, kbN int, err error) {
	indexPath := filepath.Join(dataDir, store.IndexDBFile)
	if _, serr := os.Stat(indexPath); os.IsNotExist(serr) {
		return 0, 0, fmt.Errorf("预检失败: %s 不存在（先 zb import-lessons/import-knowledge 并 zb verify）", indexPath)
	}
	s, oerr := store.Open(dataDir)
	if oerr != nil {
		return 0, 0, fmt.Errorf("预检失败: 打开库: %w", oerr)
	}
	defer s.Close()
	counts, cerr := s.CountEntries()
	if cerr != nil {
		return 0, 0, fmt.Errorf("预检失败: entry 计数: %w", cerr)
	}
	for _, n := range counts[store.KindLesson] {
		lessonN += n
	}
	for _, n := range counts[store.KindKnowledge] {
		kbN += n
	}
	if lessonN < cutoverMinLessons || kbN < cutoverMinKnowledge || lessonN+kbN < cutoverMinTotal {
		return lessonN, kbN, fmt.Errorf("预检失败: 库计数不足 lessons=%d knowledge=%d（基线 66+5/总数 ≥71；先全量 import+verify）", lessonN, kbN)
	}
	entries, lerr := s.ListEntries("")
	if lerr != nil {
		return lessonN, kbN, fmt.Errorf("预检失败: %w", lerr)
	}
	contentN, ccerr := s.ContentCount()
	if ccerr != nil {
		return lessonN, kbN, fmt.Errorf("预检失败: content 计数: %w", ccerr)
	}
	if contentN != len(entries) {
		return lessonN, kbN, fmt.Errorf("预检失败: 双库行数不守恒 entry=%d content=%d", len(entries), contentN)
	}
	for _, e := range entries {
		body, ok, gerr := s.GetBody(e.EntryID)
		if gerr != nil {
			return lessonN, kbN, fmt.Errorf("预检失败: 读正文: %w", gerr)
		}
		if !ok || store.HashBody(body) != e.ContentHash {
			return lessonN, kbN, fmt.Errorf("预检失败: entry %s 正文缺失或 hash 不符（zb verify 排查）", e.EntryID)
		}
	}
	return lessonN, kbN, nil
}

// rewriteAgentsMD 字节级替换两节为新节：按标题行前缀定位区间
// [防重复犯错节首行, 跨项目知识库节之后第一个一级标题行)，其余字节
// 逐字保留；新节行尾沿用原文件主导 EOL（真实文件全 CRLF，替换后整文件
// 行尾风格不变）。projRoot 注入新节文案（见 cutoverSectionLines）。
func rewriteAgentsMD(raw []byte, projRoot string) ([]byte, error) {
	type mdLine struct {
		text  string // 不含 EOL
		start int    // 行首字节偏移
	}
	var lines []mdLine
	for off := 0; off < len(raw); {
		nl := bytes.IndexByte(raw[off:], '\n')
		var next int
		var text string
		if nl < 0 {
			text = string(raw[off:])
			next = len(raw)
		} else {
			text = strings.TrimSuffix(string(raw[off:off+nl]), "\r")
			next = off + nl + 1
		}
		lines = append(lines, mdLine{text: text, start: off})
		off = next
	}
	if len(lines) == 0 {
		return nil, fmt.Errorf("AGENTS.md 为空")
	}
	isHeading := func(t string) bool { return strings.HasPrefix(t, "# ") }
	find := func(from int, prefix string) int {
		for i := from; i < len(lines); i++ {
			if strings.HasPrefix(lines[i].text, prefix) {
				return i
			}
		}
		return -1
	}
	i1 := find(0, oldLessonsHeadingPrefix)
	if i1 < 0 {
		return nil, fmt.Errorf("AGENTS.md 未定位到旧节标题 %q（文件结构不符，人工核对后重试）", oldLessonsHeadingPrefix)
	}
	i2 := find(i1+1, oldKnowledgeHeadingPrefix)
	if i2 < 0 {
		return nil, fmt.Errorf("AGENTS.md 未定位到旧节标题 %q", oldKnowledgeHeadingPrefix)
	}
	// 两节之间不允许夹其他一级节（真实结构相邻；夹节=结构漂移，fail-closed）。
	for i := i1 + 1; i < i2; i++ {
		if isHeading(lines[i].text) {
			return nil, fmt.Errorf("AGENTS.md 两节之间出现其他一级节 %q，结构漂移拒绝改写", lines[i].text)
		}
	}
	i3 := len(lines) // 节 2 是文件末节时兜底
	for i := i2 + 1; i < len(lines); i++ {
		if isHeading(lines[i].text) {
			i3 = i
			break
		}
	}
	eol := detectEOL(raw)
	var out bytes.Buffer
	out.Write(raw[:lines[i1].start])
	for _, l := range cutoverSectionLines(projRoot) {
		out.WriteString(l)
		out.WriteString(eol)
	}
	out.WriteString(eol) // 新节末尾空行接下一节（对应原 L30）
	out.Write(raw[lines[i3].start:])
	return out.Bytes(), nil
}

// detectEOL 检测原文件主导行尾：CRLF 计数的两倍 ≥ LF 总数即判 CRLF
// （纯 CRLF：相等；纯 LF：0；混合：主导方）。新节行尾与原文件一致。
func detectEOL(raw []byte) string {
	crlf := bytes.Count(raw, []byte("\r\n"))
	lf := bytes.Count(raw, []byte("\n"))
	if crlf*2 >= lf {
		return "\r\n"
	}
	return "\n"
}

// zipBackup 打包 lessons/ 与 knowledge/ 全部文件到 dst（zip 内保留顶层
// 目录名，条目名一律 / 分隔），并生成 dst+".md5" 清单（zip 字节的 md5 hex）。
func zipBackup(dst string, srcDirs ...string) error {
	f, err := os.Create(dst)
	if err != nil {
		return err
	}
	zw := zip.NewWriter(f)
	for _, dir := range srcDirs {
		base := filepath.Base(dir)
		err = filepath.WalkDir(dir, func(path string, d fs.DirEntry, werr error) error {
			if werr != nil {
				return werr
			}
			if d.IsDir() {
				return nil
			}
			rel, rerr := filepath.Rel(dir, path)
			if rerr != nil {
				return rerr
			}
			hdr := &zip.FileHeader{Name: base + "/" + filepath.ToSlash(rel), Method: zip.Deflate}
			w, cerr := zw.CreateHeader(hdr)
			if cerr != nil {
				return cerr
			}
			src, oerr := os.Open(path)
			if oerr != nil {
				return oerr
			}
			_, cperr := io.Copy(w, src)
			src.Close()
			return cperr
		})
		if err != nil {
			f.Close()
			return fmt.Errorf("打包 %s: %w", dir, err)
		}
	}
	if err := zw.Close(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	sum, err := fileMD5(dst)
	if err != nil {
		return err
	}
	return os.WriteFile(dst+".md5", []byte(sum+"\n"), 0o644)
}

func fileMD5(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	sum := md5.Sum(b)
	return hex.EncodeToString(sum[:]), nil
}

// removeFiles 删多个文件（不存在的条目忽略；供回滚清理 zip+md5 成对产物）。
func removeFiles(paths ...string) error {
	var errs []string
	for _, p := range paths {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			errs = append(errs, fmt.Sprintf("%s: %v", p, err))
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("%s", strings.Join(errs, "; "))
	}
	return nil
}

// copyFile 字节级复制（快照与 rollback 还原共用）。
func copyFile(src, dst string) error {
	b, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return os.WriteFile(dst, b, 0o644)
}

// atomicWrite 原子写：同目录临时文件→fsync→rename 覆盖（非 JSON 字节流）。
func atomicWrite(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp) // rename 成功后空操作；失败路径兜底清理
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// moveDir 整目录移动：目标已存在即拒（fail-closed，防合并语义）；优先
// os.Rename（同盘原子），失败（跨盘）fallback 递归 copy+删。归档语义 mv 非 rm。
func moveDir(src, dst string) error {
	if _, err := os.Stat(dst); err == nil {
		return fmt.Errorf("目标已存在: %s", dst)
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := os.Rename(src, dst); err == nil {
		return nil
	}
	if err := copyDir(src, dst); err != nil {
		return err
	}
	return os.RemoveAll(src)
}

// copyDir 递归复制目录（moveDir 的跨盘 fallback；测试构造假根 fixture 复用）。
func copyDir(src, dst string) error {
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		return copyFile(p, target)
	})
}
