package ledger

// 提交事件补记（REQ-019）：子代理在各自 worktree 里的提交、git merge 产生的
// 合并提交都不经过主会话的 Bash 工具钩子，events 表里没有 commit 事件（时间
// 线缺行）。打开台账时按 git 历史幂等补齐：复用读层 loadGitCommits 的记号
// 过滤与缓存，单事务写入并推进 meta.backfill_head；HEAD 未变时只多一次
// git log -1 探测。触发点：zb trace 各子命令、zb serve 启动、台账页读接口的
// 懒触发（BackfillCommitEventsIfStale，10 秒内同一项目只检查一次）。

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	// backfillHeadMetaKey 已对齐过的 HEAD（幂等闸：值=HEAD 时不再 git log）。
	backfillHeadMetaKey = "backfill_head"
	// backfillGitTimeout 单次 git 调用硬限（非钩子热路径，允许比钩子宽松）。
	backfillGitTimeout = 5 * time.Second
)

// BackfillCommitEvents 按 git 历史补记缺失的 commit 事件，返回新插入条数。
// root 非 git 仓库/空仓库返回 (0, nil)；任何写失败返回 error 且不推进
// backfill_head（下次打开重试）。已有同 sha 事件（钩子先写入、带快照）由
// dedup_key=commit:<sha> 的 ON CONFLICT DO NOTHING 保留原事件不覆盖。
func (st *Store) BackfillCommitEvents(root string) (int, error) {
	root = strings.TrimSpace(root)
	if root == "" {
		return 0, nil
	}
	head, _, _, herr := GitHead(root, backfillGitTimeout)
	if herr != nil {
		// 非 git 仓库或空仓库（git log -1 无提交）→ 无可补记
		return 0, nil
	}
	var lastHead string
	qerr := st.db.QueryRow(`SELECT value FROM meta WHERE key=?`, backfillHeadMetaKey).Scan(&lastHead)
	if qerr != nil && !errors.Is(qerr, sql.ErrNoRows) {
		return 0, fmt.Errorf("读 meta.%s: %w", backfillHeadMetaKey, qerr)
	}
	if lastHead == head {
		return 0, nil
	}
	// HEAD 已变：清读层缓存，确保拿到当前历史（否则 10s 缓存内可能用旧列表
	// 却把 meta 推进到新 HEAD，导致新提交永远漏记）。
	resetGitCommitsCache()
	commits := loadGitCommits(root)
	refs, rerr := commitEventRefs(st.db)
	if rerr != nil {
		return 0, rerr
	}
	missing := make([]*commitInfo, 0, len(commits))
	shas := make([]string, 0, len(commits))
	for _, ci := range commits {
		if ci == nil || ci.SHA == "" || refs[strings.ToLower(ci.SHA)] {
			continue
		}
		missing = append(missing, ci)
		shas = append(shas, ci.SHA)
	}
	files := gitShowFiles(root, shas)
	inserted := 0
	err := st.writeTx(cliLockTimeout, "", func(tx *sql.Tx) error {
		for _, ci := range missing {
			ct := commitUnixFromTs(ci.Ts)
			payload := fmt.Sprintf(`{"sha":%s,"subject":%s,"commit_unix":%d,"items":%s,"files":%s,"via":"git"}`,
				jsonString(ci.SHA), jsonString(ci.Subject), ct,
				jsonStringSlice(ci.Items), jsonString(strings.Join(files[ci.SHA], "\n")))
			ok, ierr := insertEventTx(tx, formatRFC3339(time.Unix(ct, 0)), "commit",
				FirstItemID(ci.Subject), "", "git", ci.SHA, "commit:"+ci.SHA, payload)
			if ierr != nil {
				return ierr
			}
			if ok {
				inserted++
			}
		}
		// 与插入同事务推进闸门：meta 写失败则整批回滚，下次重试。
		return setMetaTx(tx, backfillHeadMetaKey, head)
	})
	if err != nil {
		return 0, err
	}
	return inserted, nil
}

// commitEventRefs 一条 SQL 取全部已有 commit 事件 ref（小写去空白，便于
// 与 git 输出的 40 位小写 sha 直接比对；不逐个 sha 查库）。
func commitEventRefs(db *sql.DB) (map[string]bool, error) {
	rows, err := db.Query(`SELECT ref FROM events WHERE kind='commit'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	refs := map[string]bool{}
	for rows.Next() {
		var ref string
		if err := rows.Scan(&ref); err != nil {
			return nil, err
		}
		if ref = strings.ToLower(strings.TrimSpace(ref)); ref != "" {
			refs[ref] = true
		}
	}
	return refs, rows.Err()
}

// commitUnixFromTs commitInfo.Ts（formatRFC3339 定长 UTC）还原为 unix 秒；
// 解析失败返回 0（payload 缺 commit_unix 时读层回退事件 ts）。
func commitUnixFromTs(ts string) int64 {
	t, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		return 0
	}
	return t.Unix()
}

// backfillCheckTTL 同一项目两次「HEAD 变没变」检查之间的最小间隔。页面刷新、
// 时间线翻页都会经过懒触发，不能每次请求都起 git 进程。
const backfillCheckTTL = 10 * time.Second

// backfillChecked 上次检查的时刻，键=数据目录|项目根（小写规范形）。
var backfillChecked sync.Map

// BackfillCommitEventsIfStale 页面读接口的懒触发。长驻的 zb serve 只在启动时
// 补一次不够——期间子代理在 worktree 的提交、合并提交仍会缺事件，要等下次
// 重启才进时间线；所以读整页/时间线首页时顺带检查：距上次检查不足
// backfillCheckTTL 直接返回，否则按「打开即升级」的方式开库补记。幂等由
// BackfillCommitEvents 保证（并发请求同时到达也不会写出重复事件）。
// 全程 fail-open：任何失败只是这一次不补，读接口照常返回。
func BackfillCommitEventsIfStale(dataDir, dbPath string) {
	if dataDir == "" || dbPath == "" {
		return
	}
	root, err := projectRootOf(dbPath)
	if err != nil || strings.TrimSpace(root) == "" {
		return
	}
	key := strings.ToLower(filepath.Clean(dataDir)) + "|" + strings.ToLower(filepath.Clean(root))
	now := time.Now()
	if last, ok := backfillChecked.Load(key); ok {
		if t, ok := last.(time.Time); ok && now.Sub(t) < backfillCheckTTL {
			return
		}
	}
	backfillChecked.Store(key, now)
	st, err := OpenExisting(dataDir, root)
	if errors.Is(err, os.ErrNotExist) {
		return // 未建库：读接口自会按「库不存在」处理
	}
	if err != nil {
		return
	}
	defer st.Close()
	if st.MigrateErr() != nil {
		return // 结构升级失败（如只读文件）：读层会给出版本提示
	}
	if _, err := st.BackfillCommitEvents(root); err != nil {
		return // 本次放弃；backfill_head 未推进，下次检查重试
	}
}
