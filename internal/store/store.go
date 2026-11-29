// Package store 实现 ZKB 双库（zkb-index.db 摘要+FTS / zkb-content.db 正文）
// 与 changelog.jsonl 事件日志的写路径。
//
// 写路径跨 index 库／content 库／changelog 文件三个介质，彼此没有共同事务
// ——是**有序多段写、非原子**（计划 T1 的「单事务」表述已在 2026-11-26 订正）。
// 各写入口的段序见各自注释；PutEntry/PromoteCandidate 定稿序（审计 P2
// 2026-11-24）：index 事务内写 entry+fts（未提交）→ content 提交 → changelog
// 追加并 fsync → index 最后提交（可见性最后放行）。任一段失败/崩溃留下的
// 中间态靠重放与 rebuild 自愈。SQL 一律参数化占位符（领域致命项 2：特殊
// 符号/编码破坏）。
package store

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite" // 纯 Go SQLite（T0 probe 实测 FTS5+trigram 可用）
)

const (
	KindLesson    = "lesson"
	KindKnowledge = "knowledge"
	// KindEnv 是跨项目环境/偏好事实（主机/VM 连接方式、编译命令套路、本地
	// 环境事实），与 lesson/knowledge 并列。kind 是数据不是事件语义：op 与
	// kind 正交（kind 随 payload 携带），changelog/sync/重放零新增枚举。
	// tags 语义=消费侧平台（win/mac/any：在哪台机器上工作时适用）。
	KindEnv = "env"

	OpAdd    = "add"
	OpUpdate = "update"
	// OpRetire：条目下线（当前写路径暂不产生，sync-apply 预留重放语义：
	// 置 entry.status='retired'，schema CHECK 限定该值）。
	OpRetire = "retire"
	// OpDelete：条目删除（zb remove）。payload=被删条目全量快照（含 Body），
	// changelog 因此可追溯、可手工恢复；重放语义=幂等删三表投影（行不存在
	// 即忽略）。delete 是 entry 事件链的终态，其后不得再有同 entry_id 事件。
	OpDelete = "delete"

	// StatusRetired 与 entry.status CHECK 约束的字面量保持一致。
	StatusRetired = "retired"

	// 兼容 SQLite 的别名文件后缀（WAL 模式伴随产物，重建时一并清理）。
	dbFileIndex   = "zkb-index.db"
	dbFileContent = "zkb-content.db"
	logFile       = "changelog.jsonl"
)

// LogFile 是 changelog 文件名（导出别名：cliops sync 桥/migrate 等包外引用）。
const LogFile = logFile

// IndexDBFile/ContentDBFile 是双库文件名（导出别名，单一来源防 cmd/cliops
// 各处字面量漂移——v3 遗留③收敛）。
const (
	IndexDBFile   = dbFileIndex
	ContentDBFile = dbFileContent
)

// Payload 是一条条目的全量数据（entry 行字段 + 正文），亦作 changelog payload 结构。
type Payload struct {
	Kind  string `json:"kind"`
	Shard string `json:"shard"`
	Ref   string `json:"ref"`
	// EntryID 是写路径的可选精确身份：非空时 PutEntry 按它定位而非
	// (kind,ref)，用于同 ref 多条时的消歧（schema v2 起 ref 允许重复）。
	// json:"-" —— 它不是 changelog 载荷字段：事件身份在 Event.entry_id，
	// 写进 payload 只会制造冗余键并让新旧事件形态分叉；存量事件重放因此
	// 逐字不受影响。
	EntryID  string `json:"-"`
	Title    string `json:"title"`
	Summary  string `json:"summary"`
	Aliases  string `json:"aliases"`
	DateRaw  string `json:"date_raw"`
	DateNorm string `json:"date_norm"`
	HitCount int64  `json:"hit_count"`
	// LastHit 是最近一次 bump 日期（YYYY-MM-DD，本地时区）。add/import 不设
	// （空串），仅 zb bump / HTTP promote 写——changelog 旧事件缺该键时
	// 反序列化为空串，天然兼容。omitempty 兼容 add 事件的既有形态。
	LastHit     string `json:"last_hit,omitempty"`
	ContentHash string `json:"content_hash"`
	Body        string `json:"body"`
	// Tags 是逗号分隔受控标签（空=通用恒入选注入）；Basic 是基础席标志
	// （注入排序第一键）。entry 事件经 PutEntry 自动携带；旧事件缺键
	// 反序列化为零值，天然兼容。omitempty 保持 add 事件的既有形态。
	Tags  string `json:"tags,omitempty"`
	Basic bool   `json:"basic,omitempty"`
}

// Entry 是 index 库 entry 行（读路径）。
type Entry struct {
	ID          int64
	EntryID     string
	Kind        string
	Shard       string
	Ref         string
	Title       string
	Summary     string
	Aliases     string
	DateRaw     string
	DateNorm    string
	HitCount    int64
	LastHit     string
	Status      string
	ContentHash string
	Tags        string // 逗号分隔受控标签；空=通用（恒入选注入）
	Basic       bool   // 基础席标志（注入排序第一键）
}

// Event 是 changelog.jsonl 的一行。
type Event struct {
	TS      string  `json:"ts"`
	Op      string  `json:"op"`
	EntryID string  `json:"entry_id"`
	Payload Payload `json:"payload"`
}

// Store 持有双库连接与 changelog 路径。
type Store struct {
	dataDir string
	index   *sql.DB
	content *sql.DB
	logPath string
}

// dsn 生成 modernc.org/sqlite 的写连接 file: URI（WAL + busy_timeout 2000ms，
// 领域致命项 3；_txlock=immediate，C4 2026-11-26）。路径中的 URI 元字符逐个
// 转义，盘符冒号与斜杠保持原样。
//
// _txlock=immediate：Begin() 即 BEGIN IMMEDIATE 先取写锁，锁被他持有时受
// busy_timeout 等待（modernc v1.58.0：newConn 读 _txlock 存 beginMode，newTx
// 对非 ReadOnly 事务发 "begin "+beginMode；取锁时 busy handler 生效）。
// 不加时 DEFERRED 事务「先读后写」（PutEntry 的 locate→UPDATE、Promote 的
// 取号→插入等全部写路径）在并发写者下升级写锁立即失败：对方已提交=读快照
// 陈旧→SQLITE_BUSY_SNAPSHOT(517)（重试不可能成功，busy handler 不被调用，
// 实测 583µs 即返回）；对方持写锁未提交=SQLITE_BUSY(5)。DSN 里的
// busy_timeout 因此形同虚设（修复前并发闸实测 60 次写失败 38 次，全是
// locked）。
// 代价=事务内的读也持写锁。包内全部 Begin() 均为写路径且事务短（无网络/长
// 循环夹在事务内；唯一「只读即返回」的分支是 PutEntry 的 noop，持锁仅一次
// locate 的时间），串行化成本可接受。只读连接不经本函数（analyze.RoDSN
// mode=ro），语义不变。
func dsn(path string) string {
	p := filepath.ToSlash(path)
	p = strings.NewReplacer("%", "%25", " ", "%20", "?", "%3F", "#", "%23").Replace(p)
	return "file:" + p + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(2000)&_txlock=immediate"
}

// Open 打开（或创建）dataDir 下的双库与 changelog，并确保 schema 就位。
//
// 冷路径（库已初始化）零写事务：DDL（CREATE ... IF NOT EXISTS）与
// INSERT OR IGNORE 即使最终 no-op，SQLite 也以写模式开始事务——他人持
// 写锁时（serve/analyze 在写）query/inject 的只读 Open 会被 busy_timeout
// 卡满 2s 甚至 SQLITE_BUSY 失败（终验 P1-3）。schema 探测成功即证明初始
// 化完成过，跳过全部写语句；仅真新建/缺键时才执行 DDL（此时拿写锁合理）。
func Open(dataDir string) (*Store, error) {
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return nil, fmt.Errorf("创建数据目录 %s: %w", dataDir, err)
	}
	idx, err := sql.Open("sqlite", dsn(filepath.Join(dataDir, dbFileIndex)))
	if err != nil {
		return nil, err
	}
	tunePool(idx)
	if err := ensureSchema(idx, indexSchema, `SELECT value FROM meta WHERE key='schema_version'`); err != nil {
		idx.Close()
		return nil, fmt.Errorf("初始化 zkb-index.db: %w", err)
	}
	// schema v2 迁移（去 UNIQUE(kind,shard,ref)）：必须早于其余迁移——它们
	// 的写路径（migrateTagsProject 走 PutEntry）须运行在 v2 结构上。已是 v2
	// 或全新库零写返回。失败即拒绝打开（禁在旧约束下继续运行）。
	if err := migrateEntryRefUnique(idx); err != nil {
		idx.Close()
		return nil, fmt.Errorf("迁移 zkb-index.db schema v2: %w", err)
	}
	// knowledge 部分唯一索引兜底（P1）：v2 迁移事务内已随表重建建立；先前版本
	// 建出的 v2 库（无该索引）在此幂等补建——索引在则零写返回，建索引失败
	// （存量重复 slug）一律报错，禁在无 DB 级兜底的状态下继续运行。
	if err := migrateKnowledgeRefUnique(idx); err != nil {
		idx.Close()
		return nil, fmt.Errorf("校验 zkb-index.db knowledge 唯一索引: %w", err)
	}
	// entry.kind CHECK 约束升级（补 'env'，2026-11-18）：旧 CHECK 库整表重建
	// （SQLite 无法 ALTER 修改 CHECK）。探测即过=零写返回（保 Open 冷路径）；
	// 失败一律报错拒绝打开（禁在旧 CHECK 下继续运行——env 写入必炸）。
	if err := migrateEntryKindEnv(idx); err != nil {
		idx.Close()
		return nil, fmt.Errorf("迁移 zkb-index.db entry kind CHECK: %w", err)
	}
	// usage_snapshot 增量列迁移（v2 cache_write/reasoning）：探测只读，
	// 列齐即零写返回（保 Open 冷路径零写事务），仅旧库缺列才 ALTER。
	if err := migrateUsageSnapshot(idx); err != nil {
		idx.Close()
		return nil, fmt.Errorf("迁移 zkb-index.db usage_snapshot: %w", err)
	}
	// candidate 增量列迁移（v2 note=终态决策留痕）：同款幂等探测。
	if err := migrateCandidateNote(idx); err != nil {
		idx.Close()
		return nil, fmt.Errorf("迁移 zkb-index.db candidate: %w", err)
	}
	// ignored_signature 忽略白名单（T3）：旧库 ensureSchema 短路，此处幂等
	// 补表（表在零写返回；新库已由 indexSchema 建过，探测即过）。
	if err := migrateIgnoredSignature(idx); err != nil {
		idx.Close()
		return nil, fmt.Errorf("迁移 zkb-index.db ignored_signature: %w", err)
	}
	cont, err := sql.Open("sqlite", dsn(filepath.Join(dataDir, dbFileContent)))
	if err != nil {
		idx.Close()
		return nil, err
	}
	tunePool(cont)
	if err := ensureSchema(cont, contentSchema, `SELECT 1 FROM sqlite_master WHERE type='table' AND name='content'`); err != nil {
		idx.Close()
		cont.Close()
		return nil, fmt.Errorf("初始化 zkb-content.db: %w", err)
	}
	logPath := filepath.Join(dataDir, logFile)
	f, err := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		idx.Close()
		cont.Close()
		return nil, fmt.Errorf("打开 changelog: %w", err)
	}
	f.Close()
	st := &Store{dataDir: dataDir, index: idx, content: cont, logPath: logPath}
	// tag/project 体系迁移（建表+种子+entry 加列+shard→tags 回填）：挂 Store
	// 构造后——回填走 PutEntry 需要 changelog 已打开。全就位时零写返回。
	if err := st.migrateTagsProject(); err != nil {
		st.Close()
		return nil, fmt.Errorf("迁移 tag 体系: %w", err)
	}
	return st, nil
}

// tunePool 限池（O5）：WAL 模式下单写多读，database/sql 缺省无上限会按
// 并发请求线性开连接（analyze 直查 + MCP + HTTP UI 同进程并发时连接爆
// 炸）；8 写 4 闲 + 30min 生命周期兼顾本机低并发与句柄收敛。
func tunePool(db *sql.DB) {
	db.SetMaxOpenConns(8)
	db.SetMaxIdleConns(4)
	db.SetConnMaxLifetime(30 * time.Minute)
}

// entryTableCols 是 entry 表的列定义（单一来源）：新建库 DDL 与 v2 迁移的
// 重建表 CREATE 都由此拼装，防两处 DDL 漂移。
//
// 不变量：UNIQUE 只保留 entry_id（唯一身份）；(kind, shard, ref) 自 schema v2
// 起允许重复（数字编号降级为展示序号，2026-11-02 计划 D1），查询性能由
// idx_entry_kind_shard_ref 非唯一索引承担。
const entryTableCols = `
		id INTEGER PRIMARY KEY,
		entry_id TEXT NOT NULL UNIQUE,
		kind TEXT NOT NULL CHECK(kind IN ('lesson','knowledge','env')),
		shard TEXT NOT NULL,
		ref TEXT NOT NULL,
		title TEXT NOT NULL,
		summary TEXT NOT NULL DEFAULT '',
		aliases TEXT NOT NULL DEFAULT '',
		date_raw TEXT NOT NULL DEFAULT '',
		date_norm TEXT NOT NULL DEFAULT '',
		hit_count INTEGER NOT NULL DEFAULT 0,
		last_hit TEXT NOT NULL DEFAULT '',
		status TEXT NOT NULL DEFAULT 'active' CHECK(status IN ('active','candidate','retired')),
		content_hash TEXT NOT NULL,
		tags TEXT NOT NULL DEFAULT '',
		basic INTEGER NOT NULL DEFAULT 0`

// entryRefIndexDDL 是 (kind, shard, ref) 非唯一索引：v2 去唯一约束后保查询
// 性能（迁移路径同样执行，见 migrateEntryRefUnique）。
const entryRefIndexDDL = `CREATE INDEX IF NOT EXISTS idx_entry_kind_shard_ref ON entry(kind, shard, ref)`

// knowledgeRefUniqueDDL 是 knowledge 的 (kind, shard, ref) 部分唯一索引：表级
// UNIQUE 在 v2 移除后 lesson 的 ref 允许重复，但 knowledge 的 ref 是人写 slug
// （写入路径按旧语义保留唯一）——应用层预检（knowledgeRefTakenTx）之外的
// DB 级兜底，防两个并发事务同时通过预检后各自插入。WHERE kind='knowledge'
// 使 lesson 的同号多条目不受影响。
const knowledgeRefUniqueDDL = `CREATE UNIQUE INDEX IF NOT EXISTS idx_entry_kb_unique ON entry(kind, shard, ref) WHERE kind='knowledge'`

var indexSchema = []string{
	`CREATE TABLE IF NOT EXISTS meta(key TEXT PRIMARY KEY, value TEXT)`,
	`CREATE TABLE IF NOT EXISTS entry(` + entryTableCols + `
	)`,
	entryRefIndexDDL,
	// knowledge 部分唯一索引（DB 级 slug 唯一兜底；lesson 不受约束）。
	knowledgeRefUniqueDDL,
	`CREATE VIRTUAL TABLE IF NOT EXISTS entry_fts USING fts5(
		entry_id UNINDEXED, title, summary, aliases, tokenize='trigram'
	)`,
	`CREATE TABLE IF NOT EXISTS usage_snapshot(
		date TEXT, session_id TEXT, agent_kind TEXT, model TEXT,
		tok_in INTEGER, tok_out INTEGER, cache_read INTEGER,
		cache_write INTEGER NOT NULL DEFAULT 0, reasoning INTEGER NOT NULL DEFAULT 0,
		phantom INTEGER DEFAULT 0,
		PRIMARY KEY(date, session_id, model)
	)`,
	`CREATE TABLE IF NOT EXISTS daily_report(date TEXT PRIMARY KEY, summary_json TEXT NOT NULL)`,
	`CREATE TABLE IF NOT EXISTS session_cache(
		session_id TEXT PRIMARY KEY, date TEXT, tokens INTEGER, anomalies_json TEXT NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS candidate(
		id INTEGER PRIMARY KEY, source_session TEXT, signature TEXT NOT NULL,
		draft TEXT NOT NULL, status TEXT NOT NULL DEFAULT 'candidate', created TEXT NOT NULL,
		note TEXT NOT NULL DEFAULT '',
		kind TEXT NOT NULL DEFAULT 'lesson'
	)`,
	// T3 忽略白名单（新库直建；旧库 ensureSchema 因 schema_version 键已在而
	// 短路，由 Open 尾部 migrateIgnoredSignature 幂等补齐——DDL 单一事实源
	// 在 ignored_store.go）。
	ignoredSignatureDDL,
	// tag 受控词表（新库直建；旧库缺表时 ensureSchema 因 schema_version 键
	// 已在而短路，由 migrateTagsProject 幂等补齐）。
	`CREATE TABLE IF NOT EXISTS tag(
		slug TEXT PRIMARY KEY,
		name TEXT NOT NULL,
		kind TEXT NOT NULL CHECK(kind IN ('language','domain','tool','platform')),
		builtin INTEGER NOT NULL DEFAULT 1
	)`,
	// schema_version 键写入 index 库：既是版本标记，也是 ensureSchema 的
	// 探测锚点（该键在 ⟺ indexSchema 全套 DDL 已执行过）。v2 = 去
	// UNIQUE(kind,shard,ref)，旧库由 migrateEntryRefUnique 升级。
	`INSERT OR IGNORE INTO meta(key, value) VALUES ('schema_version', '2')`,
}

// ensureSchema 保证 schema 就位：probe 只读探测成功（schema_version 键在 /
// content 表在）即认定初始化完成过，零写语句返回；探测失败（新库/缺键/
// 表未建）才执行 DDL 列表。probe 用 Scan(&string)：SELECT 1 的整数结果
// 经 database/sql asString 转换，两种形态统一处理。
func ensureSchema(db *sql.DB, ddl []string, probe string) error {
	var v string
	if err := db.QueryRow(probe).Scan(&v); err == nil {
		return nil
	}
	for _, d := range ddl {
		if _, err := db.Exec(d); err != nil {
			return err
		}
	}
	return nil
}

// refUniqueIndex 探测 entry 上列恰为 (kind, shard, ref) 的**非 partial** UNIQUE
// 索引（schema v1 的表级 UNIQUE(kind, shard, ref)），返回索引名；无则空串。
// partial 索引必须排除：v2 的 knowledge 部分唯一索引 idx_entry_kb_unique 列
// 同为 (kind,shard,ref)，若把它当成 v1 残留，迁移会反复重建表并最终以
// 「仍存在旧唯一索引」拒绝打开。
// 纯只读，是 Open 冷路径零写事务（见 Open 注释）的前提。
func refUniqueIndex(db *sql.DB) (string, error) {
	rows, err := db.Query(`PRAGMA index_list(entry)`)
	if err != nil {
		return "", fmt.Errorf("探测 entry 索引: %w", err)
	}
	defer rows.Close()
	var unique []string
	for rows.Next() {
		var seq, isUnique, partial int
		var name, origin string
		if err := rows.Scan(&seq, &name, &isUnique, &origin, &partial); err != nil {
			return "", fmt.Errorf("读取 entry 索引行: %w", err)
		}
		if isUnique == 1 && partial == 0 {
			unique = append(unique, name)
		}
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("读取 entry 索引: %w", err)
	}
	for _, name := range unique {
		cols, err := indexColumns(db, name)
		if err != nil {
			return "", err
		}
		if len(cols) == 3 && cols[0] == "kind" && cols[1] == "shard" && cols[2] == "ref" {
			return name, nil
		}
	}
	return "", nil
}

// indexColumns 按 seqno 顺序返回索引列名（PRAGMA index_info）。
func indexColumns(db *sql.DB, index string) ([]string, error) {
	// 索引名来自 PRAGMA，均为 SQLite 生成的安全标识符；仍拒绝含双引号的
	// 异常形态（双引号是 SQLite 标识符转义符，含它无法安全内联）。
	if strings.ContainsRune(index, '"') {
		return nil, nil
	}
	rows, err := db.Query(`PRAGMA index_info("` + index + `")`)
	if err != nil {
		return nil, fmt.Errorf("探测索引 %s 列: %w", index, err)
	}
	defer rows.Close()
	var cols []string
	for rows.Next() {
		var seqno, cid int
		var col string
		if err := rows.Scan(&seqno, &cid, &col); err != nil {
			return nil, fmt.Errorf("读取索引 %s 列行: %w", index, err)
		}
		for len(cols) <= seqno {
			cols = append(cols, "")
		}
		cols[seqno] = col
	}
	return cols, rows.Err()
}

// tableColumns 返回表的列名集合（PRAGMA table_info）。表不存在返回空集；
// table 为调用方常量（不接受外部输入，无注入面）。
func tableColumns(db *sql.DB, table string) (map[string]bool, error) {
	rows, err := db.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		return nil, fmt.Errorf("探测 %s 列: %w", table, err)
	}
	defer rows.Close()
	out := make(map[string]bool)
	for rows.Next() {
		var cid, notNull, pk int
		var name, ctype string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notNull, &dflt, &pk); err != nil {
			return nil, fmt.Errorf("读取 %s 列行: %w", table, err)
		}
		out[name] = true
	}
	return out, rows.Err()
}

// migrateEntryRefUnique 把 schema v1 的 entry 表升级到 v2：删表级
// UNIQUE(kind, shard, ref)（SQLite 无法 DROP 表级约束，只能整表重建）、
// 建 lesson 的非唯一索引与 knowledge 的部分唯一索引、FTS 按新 rowid 全量
// 重灌、schema_version 置 2。
//
// 触发条件是探测到 (kind, shard, ref) 三列 UNIQUE 索引；无此类索引（全新
// 库或已是 v2）零写返回，保 Open 冷路径零写事务。SQLite 的
// CREATE TABLE IF NOT EXISTS 不会改动既有表的约束，正是沉默失效点——因此
// 迁移失败一律报错，绝不在旧约束下继续运行（提示 zb rebuild 兜底）。
// 迁移是单事务：CREATE entry_v2 → 全列搬运（保留 id，FTS rowid 与 entry.id
// 对齐的语义随之迁移）→ DROP/RENAME → 索引 → FTS 重灌 → 版本号。
func migrateEntryRefUnique(db *sql.DB) error {
	idx, err := refUniqueIndex(db)
	if err != nil {
		return err
	}
	if idx == "" {
		return nil
	}
	// 旧库可能早于 tag 体系（缺 tags/basic 列）：只搬存在的列，缺列取新表
	// 默认值——与随后 migrateTagsProject 的 ALTER ADD COLUMN 口径一致。
	existing, err := tableColumns(db, "entry")
	if err != nil {
		return err
	}
	var move []string
	for _, c := range []string{"id", "entry_id", "kind", "shard", "ref", "title", "summary",
		"aliases", "date_raw", "date_norm", "hit_count", "last_hit", "status",
		"content_hash", "tags", "basic"} {
		if existing[c] {
			move = append(move, c)
		}
	}
	moveCols := strings.Join(move, ", ")
	// knowledge 部分唯一索引随重建一并建立：存量库若有重复 slug，建索引必然
	// 失败。先查重给出可读诊断（fail-closed：禁在无 DB 兜底的状态下继续运行）。
	if dups, err := duplicateKnowledgeRefs(db); err != nil {
		return err
	} else if len(dups) > 0 {
		return fmt.Errorf("schema v2 迁移中止：knowledge 存在重复 (kind,shard,ref) %s，无法建部分唯一索引；先清理重复条目后重试",
			strings.Join(dups, "、"))
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() // noop：Commit 后回滚是空操作
	// entry_fts 无触发器（代码手维护，见 indexSchema）：旧行 rowid 指向被
	// 废弃的表，必须全清后由新 entry 重插，否则检索指向错误行。
	for _, stmt := range []string{
		`CREATE TABLE entry_v2(` + entryTableCols + `
		)`,
		`INSERT INTO entry_v2(` + moveCols + `) SELECT ` + moveCols + ` FROM entry`,
		`DROP TABLE entry`,
		`ALTER TABLE entry_v2 RENAME TO entry`,
		entryRefIndexDDL,
		// 顺序：重建表 → lesson 非唯一索引 → knowledge 部分唯一索引 →
		// FTS 重灌 → 版本置 2。
		knowledgeRefUniqueDDL,
		`DELETE FROM entry_fts`,
		`INSERT INTO entry_fts(rowid, entry_id, title, summary, aliases)
		 SELECT id, entry_id, title, summary, aliases FROM entry`,
		`INSERT INTO meta(key, value) VALUES ('schema_version', '2')
		 ON CONFLICT(key) DO UPDATE SET value='2'`,
	} {
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("schema v2 迁移失败（事务已回滚，旧库原样；可 zb rebuild 兜底）: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("schema v2 迁移提交失败: %w", err)
	}
	// 提交后复核：旧 3 列唯一索引必须消失，否则 fail-closed 拒绝继续运行。
	// （knowledge 部分唯一索引因 partial=1 不参与该探测，不会被误判。）
	if left, err := refUniqueIndex(db); err != nil {
		return err
	} else if left != "" {
		return fmt.Errorf("schema v2 迁移后仍存在 (kind,shard,ref) 唯一索引 %s：请停 serve 后执行 zb rebuild", left)
	}
	return nil
}

// migrateKnowledgeRefUnique 为「已是 v2 但缺 knowledge 部分唯一索引」的库幂等
// 补建 idx_entry_kb_unique（该索引随本次改造引入，先前版本迁移出的 v2 库没有）。
//
// 探测索引存在即零写返回（保 Open 冷路径零写事务，见 Open 注释）。建库失败
// （存量 knowledge 重复 slug）一律报错——禁在应用层预检是唯一唯一性保障的
// 状态下继续运行（并发可穿透）。
func migrateKnowledgeRefUnique(db *sql.DB) error {
	var n int
	if err := db.QueryRow(
		`SELECT count(*) FROM sqlite_master WHERE type='index' AND name='idx_entry_kb_unique'`).Scan(&n); err != nil {
		return fmt.Errorf("探测 knowledge 唯一索引: %w", err)
	}
	if n > 0 {
		return nil
	}
	// 极旧/半初始化库可能没有 entry 表（schema_version 键在 → ensureSchema
	// 短路跳过建表）：无约束可补，保持既有容忍语义。
	if err := db.QueryRow(
		`SELECT count(*) FROM sqlite_master WHERE type='table' AND name='entry'`).Scan(&n); err != nil {
		return fmt.Errorf("探测 entry 表: %w", err)
	}
	if n == 0 {
		return nil
	}
	if dups, err := duplicateKnowledgeRefs(db); err != nil {
		return err
	} else if len(dups) > 0 {
		return fmt.Errorf("knowledge 存在重复 (kind,shard,ref) %s，无法建唯一索引 idx_entry_kb_unique；先清理重复条目后重试",
			strings.Join(dups, "、"))
	}
	if _, err := db.Exec(knowledgeRefUniqueDDL); err != nil {
		return fmt.Errorf("建 knowledge 唯一索引 idx_entry_kb_unique 失败: %w", err)
	}
	return nil
}

// migrateEntryKindEnv 把 entry.kind CHECK 约束缺 'env' 的存量库升级到含 env
// 的约束（2026-11-18 kind=env 全链）：SQLite 无法 ALTER 修改列 CHECK，只能
// 整表重建——同构 schema v2 迁移的 CREATE 新表→全列搬运→DROP/RENAME 路径。
// 探测 sqlite_master.sql 含 'env' 即零写返回：全新库由 indexSchema 直建新
// 约束、已升级库复检即过，均保 Open 冷路径零写事务。重建失败一律报错拒绝
// 打开（旧 CHECK 下 env 写入必炸，沉默继续=延迟爆炸）。
func migrateEntryKindEnv(db *sql.DB) error {
	var tableSQL string
	err := db.QueryRow(`SELECT sql FROM sqlite_master WHERE type='table' AND name='entry'`).Scan(&tableSQL)
	if errors.Is(err, sql.ErrNoRows) {
		return nil // 极旧/半初始化库无 entry 表：无可迁移（同 migrateKnowledgeRefUnique 容忍语义）
	}
	if err != nil {
		return fmt.Errorf("探测 entry 表 DDL: %w", err)
	}
	if strings.Contains(tableSQL, `'env'`) {
		return nil
	}
	// 旧库可能早于 tag 体系（缺 tags/basic 列）：只搬存在的列，缺列取新表
	// 默认值——与 migrateEntryRefUnique 的动态列口径一致。
	existing, err := tableColumns(db, "entry")
	if err != nil {
		return err
	}
	var move []string
	for _, c := range []string{"id", "entry_id", "kind", "shard", "ref", "title", "summary",
		"aliases", "date_raw", "date_norm", "hit_count", "last_hit", "status",
		"content_hash", "tags", "basic"} {
		if existing[c] {
			move = append(move, c)
		}
	}
	moveCols := strings.Join(move, ", ")
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() // noop：Commit 后回滚是空操作
	// entry_fts 无触发器（代码手维护）：保留 id 故 rowid 映射理论不变，
	// 重灌为同款保险（防半旧状态残留）。索引随重建一并建立。
	for _, stmt := range []string{
		`CREATE TABLE entry_env(` + entryTableCols + `)`,
		`INSERT INTO entry_env(` + moveCols + `) SELECT ` + moveCols + ` FROM entry`,
		`DROP TABLE entry`,
		`ALTER TABLE entry_env RENAME TO entry`,
		entryRefIndexDDL,
		knowledgeRefUniqueDDL,
		`DELETE FROM entry_fts`,
		`INSERT INTO entry_fts(rowid, entry_id, title, summary, aliases)
		 SELECT id, entry_id, title, summary, aliases FROM entry`,
	} {
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("entry kind CHECK 迁移失败（事务已回滚，旧库原样；可 zb rebuild 兜底）: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("entry kind CHECK 迁移提交失败: %w", err)
	}
	// 提交后复核：DDL 必须已含 'env'，否则 fail-closed 拒绝继续运行。
	var after string
	if err := db.QueryRow(`SELECT sql FROM sqlite_master WHERE type='table' AND name='entry'`).Scan(&after); err != nil {
		return err
	}
	if !strings.Contains(after, `'env'`) {
		return fmt.Errorf("entry kind CHECK 迁移后 DDL 仍不含 'env'：请停 serve 后执行 zb rebuild")
	}
	return nil
}

// duplicateKnowledgeRefs 返回 knowledge 重复 (shard,ref) 的键样例（最多 5 组）。
// 建部分唯一索引前的可读诊断用：SQLite 的 UNIQUE constraint failed 不带具体键。
func duplicateKnowledgeRefs(db *sql.DB) ([]string, error) {
	rows, err := db.Query(`SELECT shard, ref, count(*) FROM entry
		WHERE kind='knowledge' GROUP BY shard, ref HAVING count(*) > 1
		ORDER BY shard, ref LIMIT 5`)
	if err != nil {
		return nil, fmt.Errorf("探测 knowledge 重复 slug: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var shard, ref string
		var n int
		if err := rows.Scan(&shard, &ref, &n); err != nil {
			return nil, fmt.Errorf("读取 knowledge 重复 slug 行: %w", err)
		}
		out = append(out, fmt.Sprintf("%s#%s×%d", shard, ref, n))
	}
	return out, rows.Err()
}

var contentSchema = []string{
	`CREATE TABLE IF NOT EXISTS content(
		entry_id TEXT PRIMARY KEY, body TEXT NOT NULL, updated INTEGER NOT NULL
	)`,
}

// Close 关闭双库连接。
func (s *Store) Close() error {
	err1 := s.index.Close()
	err2 := s.content.Close()
	return errors.Join(err1, err2)
}

// Checkpoint 对双库执行 wal_checkpoint(TRUNCATE)：把 WAL 内容落进主库文件
// 并截断 WAL，使 .db 文件自包含（migrate-data 拷贝前调用——只拷 .db 不拷
// -wal/-shm 的前提）。busy!=0 表示有并发连接持读锁未完成，返回错误。
func (s *Store) Checkpoint() error {
	for _, db := range []struct {
		name   string
		handle *sql.DB
	}{
		{IndexDBFile, s.index}, {ContentDBFile, s.content},
	} {
		var busy, log, ckpt int
		if err := db.handle.QueryRow(`PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &log, &ckpt); err != nil {
			return fmt.Errorf("%s wal_checkpoint(TRUNCATE): %w", db.name, err)
		}
		if busy != 0 {
			return fmt.Errorf("%s wal_checkpoint 未完成（busy=%d，有并发连接持锁；停 serve 后重试）", db.name, busy)
		}
	}
	return nil
}

// PutEntry 是唯一写路径。定位（身份化，schema v2）：
//   - p.EntryID 非空 → 按 entry_id 精确定位（唯一身份）：缺则 add（沿用该
//     ID），存在则 update 且保持原 ID；
//   - 否则按 (kind, ref)——shard 是可迁移字段而非身份的一部分：0 行 → add，
//     1 行 → update，多行 → fail-closed 并列全部候选 entry_id（禁任取一行、
//     禁静默覆盖）。
//
// 更新语义：
//   - 命中且全部字段（含 shard/content_hash/hit_count）相同 → noop，零写入零日志；
//   - 命中且有差异 → update（保留原 entry_id，shard 可迁移，fts 同步重建）。
//
// knowledge 的 ref 唯一性保留（旧语义逐字）：add 落位前 (kind,shard,ref) 已被
// 占用 → ErrConflict。ref 是人写 slug（kb-N/语义名），重复会破坏 importer 的
// seen[ref] 与人工检索（计划领域致命项 6：知识通道不动）。lesson 的 ref 是
// 展示序号，允许重复。
// content_hash 恒由 body 现算（sha256 hex），调用方无需也无法注入。
func (s *Store) PutEntry(p Payload) (op string, entryID string, err error) {
	p.ContentHash = HashBody(p.Body)

	tx, err := s.index.Begin()
	if err != nil {
		return "", "", err
	}
	defer tx.Rollback() // noop：Commit 后回滚是空操作

	exist, err := locateEntryTx(tx, p)
	if err != nil {
		return "", "", err
	}
	if exist == nil {
		// knowledge：add 前复检 (kind,shard,ref) 占位（旧唯一性语义；lesson 跳过）。
		if eid, err := knowledgeRefTakenTx(tx, p); err != nil {
			return "", "", err
		} else if eid != "" {
			return "", "", fmt.Errorf("冲突: %s %s#%s 已存在（entry_id=%s），拒绝覆盖；重取编号后重试: %w",
				p.Kind, p.Shard, p.Ref, eid, ErrConflict)
		}
		entryID = p.EntryID // 显式身份：缺失即按该 ID 补齐（UNIQUE(entry_id) 兜底并发）
		if entryID == "" {
			if entryID, err = newEntryID(); err != nil {
				return "", "", err
			}
		}
		if _, err = insertEntryTx(tx, entryID, p); err != nil {
			return "", "", err
		}
		op = OpAdd
	} else {
		entryID = exist.entryID
		// noop 判定只比 DB 持久字段（Body 由 content_hash 等价表征）；shard
		// 在列：同 ref 迁移到新分片是有差异的 update，不得误判 noop。
		same := exist.shard == p.Shard && exist.title == p.Title &&
			exist.summary == p.Summary && exist.aliases == p.Aliases &&
			exist.dateRaw == p.DateRaw && exist.dateNorm == p.DateNorm &&
			exist.hitCount == p.HitCount && exist.lastHit == p.LastHit &&
			exist.hash == p.ContentHash && exist.tags == p.Tags && exist.basic == p.Basic
		if same {
			return "noop", entryID, nil // 内容与元数据全同：幂等重放，零写入
		}
		if _, err = tx.Exec(
			`UPDATE entry SET shard=?, title=?, summary=?, aliases=?, date_raw=?, date_norm=?,
			 hit_count=?, last_hit=?, content_hash=?, tags=?, basic=? WHERE id=?`,
			p.Shard, p.Title, p.Summary, p.Aliases, p.DateRaw, p.DateNorm, p.HitCount,
			p.LastHit, p.ContentHash, p.Tags, p.Basic, exist.id); err != nil {
			return "", "", err
		}
		if _, err = tx.Exec(`DELETE FROM entry_fts WHERE rowid=?`, exist.id); err != nil {
			return "", "", err
		}
		if _, err = tx.Exec(
			`INSERT INTO entry_fts(rowid, entry_id, title, summary, aliases) VALUES (?,?,?,?,?)`,
			exist.id, entryID, p.Title, p.Summary, p.Aliases); err != nil {
			return "", "", err
		}
		op = OpUpdate
	}
	// 写序（审计 P2 2026-11-24）：putContent → appendEvent(fsync) → Commit，
	// index 最后提交=可见性最后放行——失败/崩溃窗内 index 不可见而
	// changelog（唯一权威）先落，rebuild 方向自愈；旧序（Commit 先行）在
	// putContent/appendEvent 失败时会留下「index 已见而事件流无记录」的
	// 静默丢条目中间态（remove.go 事件先记后落库=既有同方向先例）。
	if op == OpAdd || op == OpUpdate {
		if err = s.putContent(entryID, p.Body); err != nil {
			return "", "", err
		}
		if err = appendEventFn(s, op, entryID, p); err != nil {
			return "", "", err
		}
	}
	if err = tx.Commit(); err != nil {
		return "", "", err
	}
	return op, entryID, nil
}

// entryState 是 locateEntryTx 定位到的既有行（PutEntry noop 比对所需的
// 全部持久字段）。
type entryState struct {
	id       int64
	entryID  string
	shard    string
	title    string
	summary  string
	aliases  string
	dateRaw  string
	dateNorm string
	hitCount int64
	lastHit  string
	hash     string
	tags     string
	basic    bool
}

// locateEntryTx 按身份定位既有行（nil=不存在）：
//   - p.EntryID 非空 → 按 entry_id（唯一身份）；
//   - 否则按 (kind, ref)：shard 是可迁移字段，不是身份的一部分。
//
// 多行命中 = 身份歧义（ref 去唯一化后可合法出现）：fail-closed 报错并列全部
// 候选 entry_id，禁 QueryRow 任取首行、禁静默覆盖他人条目。
func locateEntryTx(tx *sql.Tx, p Payload) (*entryState, error) {
	const cols = `id, entry_id, shard, title, summary, aliases, date_raw, date_norm,
		 hit_count, last_hit, content_hash, tags, basic`
	var (
		rows *sql.Rows
		err  error
	)
	if p.EntryID != "" {
		rows, err = tx.Query(`SELECT `+cols+` FROM entry WHERE entry_id=?`, p.EntryID)
	} else {
		rows, err = tx.Query(`SELECT `+cols+` FROM entry WHERE kind=? AND ref=? ORDER BY id`,
			p.Kind, p.Ref)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var found []entryState
	for rows.Next() {
		var st entryState
		if err := rows.Scan(&st.id, &st.entryID, &st.shard, &st.title, &st.summary, &st.aliases,
			&st.dateRaw, &st.dateNorm, &st.hitCount, &st.lastHit, &st.hash, &st.tags, &st.basic); err != nil {
			return nil, err
		}
		found = append(found, st)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	switch len(found) {
	case 0:
		return nil, nil
	case 1:
		return &found[0], nil
	}
	ids := make([]string, len(found))
	for i := range found {
		ids[i] = found[i].entryID
	}
	return nil, fmt.Errorf("定位歧义: %s %s#%s 命中 %d 条（entry_id=%s）；请按 entry_id 精确定位",
		p.Kind, p.Shard, p.Ref, len(found), strings.Join(ids, ", "))
}

// ErrConflict 是「目标编号已被占用」哨兵（errors.Is 判别；HTTP 层映射 409）。
// schema v2 起仅 knowledge 产生它（ref 是人写 slug，唯一性保留），lesson 的
// ref 降级为可重复展示序号。
var ErrConflict = errors.New("条目已存在")

// AddEntry 是 add 语义的受限写路径（CLI add 与 HTTP promote 用）：恒新增
// 一条条目（生成新 entry_id）。去重口径按 kind 分治：
//   - lesson：(kind,shard,ref) 允许重复（ref 是展示序号而非身份，计划 D1），
//     不做占位检查；
//   - knowledge：(kind,shard,ref) 已存在 → ErrConflict 零写入（ref 是 slug，
//     旧语义逐字保留，计划领域致命项 6）。
//
// 事务序与 PutEntry add 分支一致：entry+fts → content → changelog add。
func (s *Store) AddEntry(p Payload) (entryID string, err error) {
	p.ContentHash = HashBody(p.Body)

	tx, err := s.index.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()

	entryID, err = addEntryTx(tx, p)
	if err != nil {
		return "", err
	}
	if err = tx.Commit(); err != nil {
		return "", err
	}
	if err = s.putContent(entryID, p.Body); err != nil {
		return "", err
	}
	if err = s.appendEvent(OpAdd, entryID, p); err != nil {
		return "", err
	}
	return entryID, nil
}

// addEntryTx 是 AddEntry 的单事务内层（knowledge 占位检查 + entry_id 生成 +
// entry/fts 插入），供 AddEntry 与 PromoteCandidate 复用——后者须在同一事务
// 内追加 candidate 状态翻转，两步同生共死（见 promote.go）。
func addEntryTx(tx *sql.Tx, p Payload) (string, error) {
	if eid, err := knowledgeRefTakenTx(tx, p); err != nil {
		return "", err
	} else if eid != "" {
		return "", fmt.Errorf("冲突: %s %s#%s 已存在（entry_id=%s），拒绝覆盖；重取编号后重试: %w",
			p.Kind, p.Shard, p.Ref, eid, ErrConflict)
	}
	entryID, err := newEntryID()
	if err != nil {
		return "", err
	}
	if _, err := insertEntryTx(tx, entryID, p); err != nil {
		return "", err
	}
	return entryID, nil
}

// knowledgeRefTakenTx 报告 (kind,shard,ref) 位置是否已被占用（返回占用者
// entry_id，空=空闲）。仅对 knowledge 生效：其 ref 是人写 slug，唯一性按旧
// 语义保留（plan 领域致命项 6）；lesson 的 ref 是可重复展示序号，直接跳过。
// 旧语义逐字为「无论挂在哪个 entry_id 下，同 (kind,shard,ref) 一律冲突」。
func knowledgeRefTakenTx(tx *sql.Tx, p Payload) (string, error) {
	if p.Kind != KindKnowledge {
		return "", nil
	}
	var eid string
	err := tx.QueryRow(`SELECT entry_id FROM entry WHERE kind=? AND shard=? AND ref=?`,
		p.Kind, p.Shard, p.Ref).Scan(&eid)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return "", nil
	case err != nil:
		return "", err
	default:
		return eid, nil
	}
}

// EntriesByRef 返回 (kind, ref) 命中的全部条目（按 id 升序）。schema v2 起
// 同 ref 可对应多条：调用方须自行消歧（如 content_hash 二次匹配），禁任取首行。
func (s *Store) EntriesByRef(kind, ref string) ([]Entry, error) {
	rows, err := s.index.Query(
		`SELECT `+entryCols+` FROM entry WHERE kind=? AND ref=? ORDER BY id`, kind, ref)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return collectEntries(rows)
}

func insertEntryTx(tx *sql.Tx, entryID string, p Payload) (int64, error) {
	res, err := tx.Exec(
		`INSERT INTO entry(entry_id, kind, shard, ref, title, summary, aliases,
		 date_raw, date_norm, hit_count, last_hit, content_hash, tags, basic)
		 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		entryID, p.Kind, p.Shard, p.Ref, p.Title, p.Summary, p.Aliases,
		p.DateRaw, p.DateNorm, p.HitCount, p.LastHit, p.ContentHash, p.Tags, p.Basic)
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	// fts rowid 恒等于 entry.id，保证 join 与同步删除。
	_, err = tx.Exec(
		`INSERT INTO entry_fts(rowid, entry_id, title, summary, aliases) VALUES (?,?,?,?,?)`,
		id, entryID, p.Title, p.Summary, p.Aliases)
	return id, err
}

func (s *Store) putContent(entryID, body string) error {
	tx, err := s.content.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(
		`INSERT INTO content(entry_id, body, updated) VALUES (?,?,?)
		 ON CONFLICT(entry_id) DO UPDATE SET body=excluded.body, updated=excluded.updated`,
		entryID, body, time.Now().UnixMilli()); err != nil {
		return err
	}
	return tx.Commit()
}

// appendEventFn 事件追加入口（包级变量仅为写序测试注入失败路径用，审计
// P2 2026-11-24；生产恒走 (*Store).appendEvent，业务代码禁改写）。
var appendEventFn = (*Store).appendEvent

func (s *Store) appendEvent(op, entryID string, p Payload) error {
	ev := Event{TS: time.Now().UTC().Format(time.RFC3339), Op: op, EntryID: entryID, Payload: p}
	line, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(s.logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err = f.Write(append(line, '\n')); err != nil {
		return fmt.Errorf("追加 changelog: %w", err)
	}
	// O5：fsync 显式落盘（错误不吞——事件日志是唯一权威源，崩溃丢尾行
	// 会破坏 sync 重放一致性）。changelog 是低频写（add/bump/sync），fsync
	// 成本可接受，换取崩溃后完整性。
	if err = f.Sync(); err != nil {
		return fmt.Errorf("fsync changelog: %w", err)
	}
	return nil
}

// HashBody 返回 body 的 sha256 hex（entry.content_hash 的唯一来源）。
func HashBody(body string) string {
	sum := sha256.Sum256([]byte(body))
	return hex.EncodeToString(sum[:])
}

// newEntryID 生成 zb_<机器前缀4>_<unixms>_<rand4hex>（双机同步无撞）。
func newEntryID() (string, error) {
	host, err := os.Hostname()
	if err != nil {
		return "", err
	}
	var b strings.Builder
	for _, r := range strings.ToLower(host) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			if b.Len() == 4 {
				break
			}
		}
	}
	prefix := b.String()
	if prefix == "" {
		prefix = "host"
	}
	var rb [2]byte
	if _, err := rand.Read(rb[:]); err != nil {
		return "", err
	}
	return fmt.Sprintf("zb_%s_%d_%s", prefix, time.Now().UnixMilli(), hex.EncodeToString(rb[:])), nil
}

// DataDir 返回数据根目录（httpapi 定位 pricing.json 等数据根配置文件）。
func (s *Store) DataDir() string { return s.dataDir }

// ReadEvents 读取 changelog 全部事件（顺序）。
func (s *Store) ReadEvents() ([]Event, error) {
	data, err := os.ReadFile(s.logPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	return parseEvents(data)
}

// ParseEvents 导出包装（cliops.SyncPull 先对账后落盘用，2026-10-21
// sync-pull 原子性修复）：解析 changelog 字节流为事件序列，语义同
// parseEvents。
func ParseEvents(raw []byte) ([]Event, error) { return parseEvents(raw) }

// parseEvents 解析 changelog 字节流（全行 JSON 校验，任一行损坏即报错——
// fail-closed，绝不用半份日志继续）。
func parseEvents(raw []byte) ([]Event, error) {
	var events []Event
	for i, line := range strings.Split(strings.TrimRight(string(raw), "\n"), "\n") {
		if line == "" {
			continue
		}
		var ev Event
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			return nil, fmt.Errorf("changelog 第 %d 行解析失败: %w", i+1, err)
		}
		events = append(events, ev)
	}
	return events, nil
}

// validateReplayable 校验事件序列可在空库上全量重放：op 在 SyncApply 白名单
// （add/update/retire/delete）内，且每个 entry_id 的首事件必须是 add（空库
// 无基态，update/retire/delete 先于 add 的日志无法重建）。delete 是链终态，
// 首事件恒为 add 的约束天然排除「凭空 delete」。全部在动库之前完成。
func validateReplayable(events []Event) error {
	seen := make(map[string]bool, len(events))
	for i, ev := range events {
		switch ev.Op {
		case OpAdd, OpUpdate, OpRetire, OpDelete:
		default:
			return fmt.Errorf("changelog 第 %d 条事件 op=%q entry_id=%s：未知操作（支持 add/update/retire/delete）",
				i+1, ev.Op, ev.EntryID)
		}
		if !seen[ev.EntryID] {
			seen[ev.EntryID] = true
			if ev.Op != OpAdd {
				return fmt.Errorf("changelog 第 %d 条事件 entry %s 首事件 op=%q 非 add：空库重建无法确定基态",
					i+1, ev.EntryID, ev.Op)
			}
		}
	}
	return nil
}

// dbFiles 是双库文件及 WAL 模式伴随产物（rebuild 备份/清理的完整集合）。
var dbFiles = []string{
	dbFileIndex, dbFileIndex + "-wal", dbFileIndex + "-shm",
	dbFileContent, dbFileContent + "-wal", dbFileContent + "-shm",
}

// BuildFromChangelog 从 changelog.jsonl 全量重建双库（崩溃恢复原语）：
//  1. 先完整解析并校验 changelog——任一行 JSON 损坏 / op 不在白名单 /
//     某 entry 首事件非 add，立即报错且不动任何现有库文件（尾行截断正是
//     rebuild 的目标场景，此时库是唯一幸存数据，先删后验=自伤）；
//  2. 校验通过后把现有库文件（含 WAL/SHM）rename 为 <name>.bak-<ts> 留档
//     （而非删除）到 backupDir（空=dataDir 原位），任一 rename 失败即中止；
//  3. 空库上走 SyncApply 全量重放：add/update/retire 全事件支持，重放零
//     changelog 追加、entry_id 逐字复刻。changelog.jsonl 本身不动。
//
// 返回实际重放的事件条数。
func BuildFromChangelog(dataDir, backupDir string) (applied int, err error) {
	if backupDir == "" {
		backupDir = dataDir
	}
	if err := os.MkdirAll(backupDir, 0o755); err != nil {
		return 0, fmt.Errorf("创建备份目录 %s: %w", backupDir, err)
	}
	// changelog 缺失=空日志=合法空库。
	raw, err := os.ReadFile(filepath.Join(dataDir, logFile))
	if err != nil && !os.IsNotExist(err) {
		return 0, err
	}
	events, err := parseEvents(raw)
	if err != nil {
		return 0, fmt.Errorf("rebuild 拒绝执行（现有库未动）: %w", err)
	}
	if err := validateReplayable(events); err != nil {
		return 0, fmt.Errorf("rebuild 拒绝执行（现有库未动）: %w", err)
	}

	ts := time.Now().Format("20060102-150405.000")
	for _, f := range dbFiles {
		src := filepath.Join(dataDir, f)
		if _, serr := os.Stat(src); os.IsNotExist(serr) {
			continue
		} else if serr != nil {
			return 0, serr
		}
		// rename 留档（非删除）到 backupDir；缺省布局 db/ 与 backup/ 同数据根
		// 同卷，跨卷 rename 会失败——显式 --data 指向其他卷时由调用方保证。
		bak := filepath.Join(backupDir, f+".bak-"+ts)
		if _, berr := os.Stat(bak); berr == nil {
			return 0, fmt.Errorf("备份目标已存在 %s（同毫秒重跑？稍后重试）", bak)
		}
		if err := os.Rename(src, bak); err != nil {
			return 0, fmt.Errorf("备份旧库 %s → %s: %w", f, bak, err)
		}
	}

	s, err := Open(dataDir)
	if err != nil {
		return 0, err
	}
	defer s.Close()
	rep, err := s.SyncApply(events)
	if err != nil {
		return 0, err
	}
	if len(rep.Conflicts) > 0 { // 空库理论无冲突：防御性兜底
		return 0, fmt.Errorf("重建对账冲突 %d 条（首条 entry_id=%s reason=%s）",
			len(rep.Conflicts), rep.Conflicts[0].EntryID, rep.Conflicts[0].Reason)
	}
	return rep.Applied, nil
}
