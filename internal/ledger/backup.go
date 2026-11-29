package ledger

// 备份/还原/体检（裁决 10）：
//   - 轮转序=A：remove bak3 → rename 2→3 → rename 1→2 → CreateTemp 字节拷贝
//     +fsync → rename bak1；3×100ms rename 重试（B，Windows 文件占用窗口）；
//   - 校验账=C：bak1 sha256 记 meta.last_backup_sha（轮转后独立小事务写，
//     doctor 比对；restore 双验=integrity_check+meta project_root 可读）；
//   - 坏库还原：integrity_check 失败的当前库 rename .corrupt-<ts> 留证，按
//     bak1→2→3 首个有效还原；健康库还原须 --force；三份全损 exit 4；
//   - 备份失败不回滚已提交事务（三路同判，调用方已按告警处理）。
//
// journal_mode=DELETE 前提下当前库文件在事务外恒一致，字节拷贝免 checkpoint
// 步骤（裁决 1 的核心收益）；拷贝全程持写锁，与他写者互斥。

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"time"
)

// backupSuffixes 轮转序（1=最新）。
var backupSuffixes = []string{".bak1", ".bak2", ".bak3"}

// renameRetry 重试参数（B：3 次×100ms，Windows rename 被读手短暂占用窗口）。
const renameRetry = 3

// metaBackupSHA 备份校验账的 meta 键。
const metaBackupSHA = "last_backup_sha"

// rotateBackups 备份轮转（调用方持锁；写已提交之后调用）。setMeta 注入
// Store.setMeta（锁内已持 Store，避免再开连接）。
func rotateBackups(dbPath string, setMeta func(key, val string) error) error {
	dir := filepath.Dir(dbPath)
	bak := func(i int) string { return dbPath + backupSuffixes[i-1] }
	// 1) remove bak3（rename-aside 先例：先删再挪，Windows rename 不覆盖存在目标的问题由序规避——目标恒先腾空）
	if err := os.Remove(bak(3)); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("删 bak3: %w", err)
	}
	// 2) rename 2→3、1→2
	if err := renameWithRetry(bak(2), bak(3)); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("轮转 bak2→bak3: %w", err)
	}
	if err := renameWithRetry(bak(1), bak(2)); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("轮转 bak1→bak2: %w", err)
	}
	// 3) 当前库字节拷贝 → CreateTemp 唯一名 +fsync → rename bak1
	src, err := os.Open(dbPath)
	if err != nil {
		return fmt.Errorf("读库备份: %w", err)
	}
	defer src.Close()
	tf, err := os.CreateTemp(dir, filepath.Base(dbPath)+".tmp")
	if err != nil {
		return fmt.Errorf("建备份临时文件: %w", err)
	}
	tmp := tf.Name()
	if _, err := io.Copy(tf, src); err != nil {
		tf.Close()
		os.Remove(tmp)
		return fmt.Errorf("拷贝备份: %w", err)
	}
	if err := tf.Sync(); err != nil {
		tf.Close()
		os.Remove(tmp)
		return fmt.Errorf("fsync 备份: %w", err)
	}
	if err := tf.Close(); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("关闭备份临时文件: %w", err)
	}
	defer os.Remove(tmp) // rename 成功后 no-op；失败防残留
	if err := renameWithRetry(tmp, bak(1)); err != nil {
		return fmt.Errorf("落位 bak1: %w", err)
	}
	// 4) 校验账：bak1 sha256 → meta.last_backup_sha（独立小事务，不再触发
	// 轮转——账写失败仅告警，doctor 会报账不符）。
	sha, err := fileSHA256(bak(1))
	if err != nil {
		return fmt.Errorf("算备份指纹: %w", err)
	}
	if err := setMeta(metaBackupSHA, sha); err != nil {
		return fmt.Errorf("记备份账: %w", err)
	}
	return nil
}

// renameWithRetry rename + 3×100ms 重试（Windows 目标被读手占用的瞬窗）。
func renameWithRetry(src, dst string) error {
	var err error
	for i := 0; i < renameRetry; i++ {
		if err = os.Rename(src, dst); err == nil {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return err
}

// atomicWriteFile 临时文件+rename 原子覆盖（审计 P3-2/P3-10 2026-11-24：
// os.WriteFile 直写可被并发读者撕到半文件；os.Rename 在 Windows 走
// MOVEFILE_REPLACE_EXISTING 可覆盖既有目标）。CreateTemp 恒 0600，perm 经
// Chmod 补齐保持旧 os.WriteFile 的 0644 权限语义。
func atomicWriteFile(path string, data []byte, perm os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name) // rename 成功后 ENOENT 无害；失败路径兜底清残
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(name, perm); err != nil {
		return err
	}
	return renameWithRetry(name, path)
}

// fileSHA256 文件内容指纹（备份账比对用）。
func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// integrityOK 库可开且 integrity_check 通过（restore 候选/doctor 共用判定）。
// ro 短开，不触碰写锁。
func integrityOK(path string) (bool, error) {
	db, err := OpenReadOnly(path)
	if err != nil {
		return false, err
	}
	defer db.Close()
	var v string
	if err := db.QueryRow(`PRAGMA integrity_check`).Scan(&v); err != nil {
		return false, err
	}
	return v == "ok", nil
}

// metaRootReadable 候选库 meta.project_root 可读（restore 双验的第二道）。
func metaRootReadable(path string) (string, bool) {
	db, err := OpenReadOnly(path)
	if err != nil {
		return "", false
	}
	defer db.Close()
	var root string
	err = db.QueryRow(`SELECT value FROM meta WHERE key='project_root'`).Scan(&root)
	if err != nil {
		return "", false
	}
	return root, true
}

// Restore 从备份还原当前库（裁决 10）：健康库须 force；坏库 rename
// .corrupt-<ts> 留证后按 bak1→2→3 首个有效（integrity_check+meta 双验）
// 还原；三份全损返回 ErrAllLoss。返回实际采用的备份路径。
func Restore(dataDir, root string, force bool) (string, error) {
	dbPath := DBPath(dataDir, root)
	if dbPath == "" {
		return "", os.ErrInvalid
	}
	healthy := false
	if fileExists(dbPath) {
		ok, err := integrityOK(dbPath)
		if err != nil {
			ok = false // 打不开=坏库
		}
		healthy = ok
	}
	if healthy && !force {
		return "", ErrHealthyNeedsForce
	}
	// 依序找首个有效备份。
	var picked string
	for i := 1; i <= 3; i++ {
		cand := dbPath + backupSuffixes[i-1]
		if !fileExists(cand) {
			continue
		}
		ok, err := integrityOK(cand)
		if err != nil || !ok {
			continue
		}
		if _, readable := metaRootReadable(cand); !readable {
			continue
		}
		picked = cand
		break
	}
	if picked == "" {
		return "", ErrAllLoss
	}
	// 覆盖写全程持写锁（与 CLI/hook 写者同一把锁）：坏库留证与原子覆盖写
	// （临时文件+rename，防并发读者撕到半库文件）在锁窗内完成——锁外覆盖
	// 写会把并发写者恰在覆盖窗内提交的事务静默丢失（P2 审计 2026-11-18）。
	// 健康库+--force 走覆盖还原不留证——用户显式确认的覆盖。
	if err := withLock(dbPath+".lock", cliLockTimeout, func() error {
		if fileExists(dbPath) && !healthy {
			aside := dbPath + ".corrupt-" + time.Now().Format("20060102-150405")
			if err := renameWithRetry(dbPath, aside); err != nil {
				return fmt.Errorf("坏库留证: %w", err)
			}
		}
		data, err := os.ReadFile(picked)
		if err != nil {
			return fmt.Errorf("读备份: %w", err)
		}
		if err := atomicWriteFile(dbPath, data, 0o644); err != nil {
			return fmt.Errorf("还原库: %w", err)
		}
		// 还原后以备份内容为准同步校验账（下次轮转自愈）；失败仅 stderr
		// 留痕不影响还原结果（doctor 会报账不符）。
		sha, serr := fileSHA256(picked)
		if serr != nil {
			log.Printf("ledger restore: 备份指纹失败（跳过校验账同步）: %v", serr)
			return nil
		}
		st, oerr := Open(dataDir, root)
		if oerr != nil {
			log.Printf("ledger restore: 校验账同步失败（下次轮转自愈）: %v", oerr)
			return nil
		}
		if merr := st.setMeta(metaBackupSHA, sha); merr != nil {
			log.Printf("ledger restore: 校验账写失败（下次轮转自愈）: %v", merr)
		}
		if cerr := st.Close(); cerr != nil {
			log.Printf("ledger restore: 校验账连接关闭失败: %v", cerr)
		}
		return nil
	}); err != nil {
		return "", err
	}
	return picked, nil
}

// DoctorCheck 单条体检结论。
type DoctorCheck struct {
	Name   string `json:"name"`
	Pass   bool   `json:"pass"`
	Detail string `json:"detail"`
}

// Doctor 体检（致命项 2）：库可开+integrity_check、meta 根一致、三份备份
// 存在性、bak1 指纹与校验账比对。只读，不写任何状态。
func Doctor(dataDir, root string) ([]DoctorCheck, error) {
	dbPath := DBPath(dataDir, root)
	var out []DoctorCheck
	add := func(name string, pass bool, detail string) {
		out = append(out, DoctorCheck{Name: name, Pass: pass, Detail: detail})
	}
	if !fileExists(dbPath) {
		add("库存在", false, dbPath+" 不存在")
		add("备份", false, "库缺失无从备份")
		return out, nil
	}
	ok, err := integrityOK(dbPath)
	add("库完整性", ok, func() string {
		if err != nil {
			return "打开失败: " + err.Error()
		}
		if !ok {
			return "integrity_check 未过"
		}
		return "integrity_check ok"
	}())
	st, err := Open(dataDir, root)
	if err != nil {
		add("meta", false, err.Error())
		add("备份", false, "库不可写开，账无法比对")
		return out, nil
	}
	defer st.Close()
	got, _ := st.MetaValue("project_root")
	add("meta 根一致", got == CanonicalRoot(root), "库内 "+got)
	account, _ := st.MetaValue(metaBackupSHA)
	bak1 := dbPath + backupSuffixes[0]
	if !fileExists(bak1) {
		add("备份 bak1", false, "缺失")
	} else {
		sha, err := fileSHA256(bak1)
		if err != nil {
			add("备份 bak1", false, err.Error())
		} else if account == "" {
			add("备份 bak1", false, "校验账缺失（旧库或账写失败）")
		} else if sha != account {
			add("备份 bak1", false, "指纹与校验账不符")
		} else {
			add("备份 bak1", true, "指纹与校验账一致")
		}
	}
	for _, suf := range backupSuffixes[1:] {
		add("备份 "+suf, fileExists(dbPath+suf), func() string {
			if fileExists(dbPath + suf) {
				return "在"
			}
			return "缺（首次写前正常）"
		}())
	}
	// checkpoint 面（工程规范 5）：两行仅展示不计健康——最近续接点时间 +
	// 写失败计数（hook fail-open 落 meta.last_cp_error；仅展示不清理）。
	if row, err := st.LatestCheckpoint(""); err != nil {
		add("checkpoint 最近", false, "查询失败: "+err.Error())
	} else if row == nil {
		add("checkpoint 最近", true, "从未")
	} else {
		add("checkpoint 最近", true, row.Ts)
	}
	cnt, _ := st.MetaValue(metaLastCPError)
	if cnt == "" {
		cnt = "0"
	}
	add("checkpoint 写失败计数", true, cnt)
	return out, nil
}
