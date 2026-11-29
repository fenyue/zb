package ledger

// md 台账迁移（裁决 13）：
//   - 列名定位解析（按表头列名索引，列序演进容错）；
//   - rowhash dedup：dedup_key=migrate:<id>:<sha16(行字段)>，ON CONFLICT
//     DO NOTHING——库内人工态优先，重跑零重复；
//   - dry-run 只解析报告不落库；
//   - 解析守卫：源存在且 REQ=0=解析器失效拒迁（exit 2，防整表静默丢失）；
//     不符行打印清单跳过不静默；
//   - 日期年份补全（'11-16' → 当年 4 位）；
//   - md 归档：LEDGER.md+明细 md 头部一行归档注记（其余字节不动），
//     migrated_at 双闸（meta 已迁或 md 已含注记均不再插）。
//
// 落库形态：整批一次锁+一次事务+一次备份轮转（writeBatch）。

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// migrateMarker 归档注记标记串（双闸的 md 侧探测键）。
const migrateMarker = "台账已迁移"

// MigrateOpts 迁移参数。
type MigrateOpts struct {
	SrcPath   string // LEDGER.md 路径（存在性由调用方/守卫判）
	DetailDir string // 明细 md 目录（ledger/；空=跳过明细注记）
	DryRun    bool
}

// MigrateResult 迁移报告（CLI 打印 / 测试断言）。
type MigrateResult struct {
	Reqs     int      // 需求行迁入数（含幂等重放）
	Bugs     int      // 缺陷行迁入数
	Progress int      // 进度行事件数
	Skipped  []string // 不符行清单（守卫要求显式列出）
	Archived []string // 本次加注记的文件
	Already  bool     // migrated_at 双闸命中（注记已存在，跳过归档）
}

// mdTable 一张 md 表的解析产物：表头列名→列索引 + 数据行（原始单元格）。
type mdTable struct {
	cols map[string]int
	rows [][]string
}

// splitRow 拆 md 表格行单元格：先保护转义竖线 \| 再按 | 拆，去边界空段。
func splitRow(line string) []string {
	const esc = "\x00ESCPIPE\x00"
	line = strings.ReplaceAll(line, `\|`, esc)
	parts := strings.Split(line, "|")
	for i := range parts {
		parts[i] = strings.TrimSpace(strings.ReplaceAll(parts[i], esc, `\|`))
	}
	if len(parts) > 0 && parts[0] == "" {
		parts = parts[1:]
	}
	if len(parts) > 0 && parts[len(parts)-1] == "" {
		parts = parts[:len(parts)-1]
	}
	return parts
}

func isSepRow(cells []string) bool {
	if len(cells) == 0 {
		return false
	}
	for _, c := range cells {
		c = strings.Trim(c, ": ")
		if c == "" || strings.Trim(c, "-") != "" {
			return false
		}
	}
	return true
}

// parseTables 提取标题含 heading 的节内第一张表；找不到返回 nil。
func parseTables(md, heading string) *mdTable {
	lines := strings.Split(md, "\n")
	inSection := false
	for i := 0; i < len(lines); i++ {
		ln := strings.TrimSpace(lines[i])
		if !inSection {
			if strings.HasPrefix(ln, "#") && strings.Contains(ln, heading) {
				inSection = true
			}
			continue
		}
		if strings.HasPrefix(ln, "## ") { // 下一节开始仍无表
			return nil
		}
		if !strings.HasPrefix(ln, "|") {
			continue
		}
		head := splitRow(ln)
		t := &mdTable{cols: map[string]int{}}
		for idx, c := range head {
			t.cols[strings.TrimSpace(c)] = idx
		}
		for j := i + 1; j < len(lines); j++ {
			row := strings.TrimSpace(lines[j])
			if !strings.HasPrefix(row, "|") {
				break
			}
			cells := splitRow(row)
			if isSepRow(cells) {
				continue
			}
			t.rows = append(t.rows, cells)
		}
		return t
	}
	return nil
}

// cell 按列名取单元格（列名定位核心；缺列/越界返回 ""）。
func (t *mdTable) cell(row []string, name string) string {
	idx, ok := t.cols[name]
	if !ok || idx >= len(row) {
		return ""
	}
	return strings.TrimSpace(row[idx])
}

// mdDateRe 前导 MM-DD 日期（可带尾随文案，如「11-16 复验审计」——本仓
// LEDGER.md 缺陷表「发现」列的既有数据形态）。
var mdDateRe = regexp.MustCompile(`^(\d{2})-(\d{2})(\s+.*)?$`)

// completeYear 日期年份补全（裁决 13）：'11-16' → 当年 '2026-11-16'；
// 「11-16 文案」→ '2026-11-16 文案'；月日越界/非日期原样返回。
func completeYear(s string, now time.Time) string {
	s = strings.TrimSpace(s)
	if m := mdDateRe.FindStringSubmatch(s); m != nil {
		mo, err1 := strconv.Atoi(m[1])
		d, err2 := strconv.Atoi(m[2])
		if err1 == nil && err2 == nil && mo >= 1 && mo <= 12 && d >= 1 && d <= 31 {
			return fmt.Sprintf("%d-%s-%s%s", now.Year(), m[1], m[2], m[3])
		}
	}
	return s
}

// migrateRow 迁移入账的行数据（解析通过后统一落库）。
type migrateRow struct {
	id      string // REQ-001 / BUG-001；进度行为空
	table   string // reqs | bugs | ""
	title   string
	source  string // req 来源 / bug 发现
	sev     string
	status  string
	deliv   string
	detail  string
	fields  string // 行字段规范形（rowhash 输入）
	payload string
}

// Migrate 执行迁移。守卫失败返回可判别错误（CLI 映射 exit 2）。
func Migrate(st *Store, opts MigrateOpts) (*MigrateResult, error) {
	src, err := os.ReadFile(opts.SrcPath)
	if err != nil {
		return nil, fmt.Errorf("读源 %s: %w", opts.SrcPath, err)
	}
	md := string(src)
	now := time.Now()
	res := &MigrateResult{}
	var rows []migrateRow

	// —— 需求表（列名定位）——
	reqT := parseTables(md, "需求表")
	if reqT != nil {
		for _, row := range reqT.rows {
			id := reqT.cell(row, "ID")
			if _, _, ok := ParseID(id); !ok || !strings.HasPrefix(id, "REQ") {
				res.Skipped = append(res.Skipped, "需求表 ID="+id+"（形态不符）")
				continue
			}
			stRaw := reqT.cell(row, "状态")
			status, ok := NormalizeStatus(stRaw)
			if !ok {
				res.Skipped = append(res.Skipped, "需求表 "+id+" 状态="+stRaw+"（非法）")
				continue
			}
			title := reqT.cell(row, "需求")
			if title == "" {
				res.Skipped = append(res.Skipped, "需求表 "+id+" 需求为空")
				continue
			}
			fields := []string{id, title, reqT.cell(row, "来源"), status,
				reqT.cell(row, "验收/交付物"), reqT.cell(row, "详情")}
			res.Reqs++
			if opts.DryRun {
				continue
			}
			rows = append(rows, migrateRow{
				id: id, table: "reqs", title: title, source: reqT.cell(row, "来源"),
				status: status, deliv: reqT.cell(row, "验收/交付物"),
				detail: reqT.cell(row, "详情"),
				fields: strings.Join(fields, "\x1f"),
				payload: fmt.Sprintf(`{"table":"reqs","fields":%s}`,
					jsonString(strings.Join(fields, " | "))),
			})
		}
	}
	// 解析守卫（B）：源存在且 REQ=0=解析器失效，拒迁防整表静默丢失。
	if res.Reqs == 0 {
		return res, fmt.Errorf("解析守卫：需求表解析出 0 行（%s），疑似解析器失效，拒迁", opts.SrcPath)
	}

	// —— 缺陷表 ——
	bugT := parseTables(md, "缺陷表")
	if bugT != nil {
		for _, row := range bugT.rows {
			id := bugT.cell(row, "ID")
			if _, _, ok := ParseID(id); !ok || !strings.HasPrefix(id, "BUG") {
				res.Skipped = append(res.Skipped, "缺陷表 ID="+id+"（形态不符）")
				continue
			}
			stRaw := bugT.cell(row, "状态")
			status, ok := NormalizeStatus(stRaw)
			if !ok {
				res.Skipped = append(res.Skipped, "缺陷表 "+id+" 状态="+stRaw+"（非法）")
				continue
			}
			sevRaw := bugT.cell(row, "级别")
			sev, ok := NormalizeSeverity(sevRaw)
			if !ok {
				res.Skipped = append(res.Skipped, "缺陷表 "+id+" 级别="+sevRaw+"（非法）")
				continue
			}
			title := bugT.cell(row, "缺陷")
			if title == "" {
				res.Skipped = append(res.Skipped, "缺陷表 "+id+" 缺陷为空")
				continue
			}
			found := completeYear(bugT.cell(row, "发现"), now)
			fields := []string{id, title, sev, found, status, bugT.cell(row, "详情")}
			res.Bugs++
			if opts.DryRun {
				continue
			}
			rows = append(rows, migrateRow{
				id: id, table: "bugs", title: title, sev: sev, source: found,
				status: status, detail: bugT.cell(row, "详情"),
				fields: strings.Join(fields, "\x1f"),
				payload: fmt.Sprintf(`{"table":"bugs","fields":%s}`,
					jsonString(strings.Join(fields, " | "))),
			})
		}
	}

	// —— 进度表（行 → migrate 事件）——
	progT := parseTables(md, "进度表")
	if progT != nil {
		for _, row := range progT.rows {
			date := completeYear(progT.cell(row, "日期"), now)
			item := progT.cell(row, "事项")
			event := progT.cell(row, "事件")
			if date == "" && item == "" && event == "" {
				continue
			}
			if date == "" || item == "" {
				res.Skipped = append(res.Skipped,
					fmt.Sprintf("进度表 行缺日期或事项（date=%q item=%q）", date, item))
				continue
			}
			res.Progress++
			if opts.DryRun {
				continue
			}
			rows = append(rows, migrateRow{
				fields: strings.Join([]string{date, item, event}, "\x1f"),
				payload: fmt.Sprintf(`{"date":%s,"item":%s,"event":%s}`,
					jsonString(date), jsonString(item), jsonString(event)),
			})
		}
	}

	if opts.DryRun {
		return res, nil
	}

	// —— 整批落库（一次锁+一次事务+一次备份轮转）——
	migratedAt, _ := st.MetaValue("migrated_at")
	res.Already = migratedAt != ""
	err = st.writeBatch(func(tx *sql.Tx) error {
		nowStr := nowRFC3339()
		for _, r := range rows {
			switch r.table {
			case "reqs":
				if _, err := tx.Exec(`INSERT INTO reqs(id,title,source,status,deliverable,detail,created_at,updated_at)
					VALUES(?,?,?,?,?,?,?,?) ON CONFLICT(id) DO NOTHING`,
					r.id, r.title, r.source, r.status, r.deliv, r.detail, nowStr, nowStr); err != nil {
					return err
				}
			case "bugs":
				if _, err := tx.Exec(`INSERT INTO bugs(id,title,severity,found,status,detail,created_at,updated_at)
					VALUES(?,?,?,?,?,?,?,?) ON CONFLICT(id) DO NOTHING`,
					r.id, r.title, r.sev, r.source, r.status, r.detail, nowStr, nowStr); err != nil {
					return err
				}
			}
			kind := "migrate"
			dk := "migrate:progress:" + sha16(r.fields)
			if r.id != "" {
				dk = "migrate:" + r.id + ":" + sha16(r.fields)
			}
			if _, err := insertEventTx(tx, nowStr, kind, r.id, "", "migrate", r.id, dk, r.payload); err != nil {
				return err
			}
		}
		if !res.Already {
			return setMetaTx(tx, "migrated_at", nowStr)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	// —— md 归档注记（migrated_at 双闸；库批已提交，注记幂等可重放）——
	if !res.Already {
		if err := archiveMD(opts.SrcPath, st.Path(), now); err != nil {
			return nil, err
		}
		res.Archived = append(res.Archived, opts.SrcPath)
		if opts.DetailDir != "" {
			ents, derr := os.ReadDir(opts.DetailDir)
			if derr != nil && !os.IsNotExist(derr) {
				return nil, fmt.Errorf("读明细目录: %w", derr)
			}
			for _, e := range ents {
				if e.IsDir() || !strings.HasSuffix(e.Name(), ".md") {
					continue
				}
				p := filepath.Join(opts.DetailDir, e.Name())
				if err := archiveMD(p, st.Path(), now); err != nil {
					return nil, err
				}
				res.Archived = append(res.Archived, p)
			}
		}
	}
	return res, nil
}

// archiveMD 在首个一级标题行后插一行归档注记（其余字节不动）；全文件已含
// 标记（md 侧双闸）或注记顶置（无标题文件）均幂等。
func archiveMD(path, dbPath string, now time.Time) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("读 %s: %w", path, err)
	}
	if strings.Contains(string(raw), migrateMarker) {
		return nil
	}
	ins := fmt.Sprintf("> %s（%s）：本文件已迁移至台账库 %s，此后为只读归档快照，禁再编辑；台账增改走 zb ledger CLI。",
		migrateMarker, now.Format("2006-01-02"), dbPath)
	lines := strings.Split(string(raw), "\n")
	out := make([]string, 0, len(lines)+2)
	inserted := false
	for _, ln := range lines {
		out = append(out, ln)
		if !inserted && strings.HasPrefix(ln, "# ") {
			out = append(out, "", ins)
			inserted = true
		}
	}
	if !inserted {
		out = append([]string{ins, ""}, lines...)
	}
	return os.WriteFile(path, []byte(strings.Join(out, "\n")), 0o644)
}
