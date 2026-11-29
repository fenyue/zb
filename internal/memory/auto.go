// auto.go：MEMORY.md 自动压缩触发面（2026-11-28 记忆治理 B3）。
//
// 两条自动触发链共用本文件的 CompactFileIfNeeded：
//   - SessionStart hook（zb inject）：注入前压当前项目索引，任何错误只落
//     stderr，绝不改变注入输出/退出码（fail-open）；
//   - ops integrate 每日收尾：失败只记 note，不阻断任务 success 判定。
//
// 阈值与 internal/cliops/doctor 的记忆体检口径对齐：doctor 预警 21000 字符/
// 170 行、硬顶 25000 字符/200 行；此处 22000/180 触发、24000 为目标，留出
// 体检预警与自动压缩之间的缓冲带。
package memory

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"unicode/utf8"

	"zb/internal/ledger"
)

const (
	// TriggerChars 是触发自动压缩的字符数：超过即压到 DefaultTargetChars。
	TriggerChars = 22000
	// TriggerLines 是触发自动压缩的行数：超过即压到 DefaultTargetChars。
	TriggerLines = 180
)

// CompactFileIfNeeded 读取 path，在超阈值（TriggerChars 字符或 TriggerLines
// 行任一）时压到 DefaultTargetChars 并原子写回：先落归档、再写索引（索引
// 里的指针不能指向不存在的归档内容；AppendArchive 去重，重跑安全）。
//
// 返回值 changed=true 表示文件已被压缩写回。文件不存在/未超阈值/压缩后无
// 变化返回零 Report + false + nil（hook 侧无需区分「没文件」与「未超阈」）。
// 读失败/归档写失败/索引写失败返回 error，调用方一律 fail-open（注入与
// ops 主流程不得因压缩失败改变行为）。
func CompactFileIfNeeded(path string) (Report, bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return Report{}, false, nil // 项目无记忆索引=正常空态
		}
		return Report{}, false, fmt.Errorf("读取记忆索引 %s: %w", path, err)
	}
	content := string(data)
	if utf8.RuneCountInString(content) <= TriggerChars && lineCount(content) <= TriggerLines {
		return Report{}, false, nil
	}

	out, rep, cerr := Compact(content, DefaultTargetChars)
	if cerr != nil {
		return Report{}, false, fmt.Errorf("压缩记忆索引 %s: %w", path, cerr)
	}
	rep.Path = path
	if !rep.Changed {
		return rep, false, nil // 已无可压缩项（全为非条目行等），不写盘
	}
	if aerr := AppendArchive(filepath.Dir(path), rep.ArchiveName, rep.ArchiveLines); aerr != nil {
		return rep, false, fmt.Errorf("归档记忆条目（%s）: %w", path, aerr)
	}
	if werr := WriteAtomic(path, []byte(out)); werr != nil {
		return rep, false, fmt.Errorf("写回记忆索引 %s: %w", path, werr)
	}
	return rep, true, nil
}

// ProjectID 复刻 ZCode 项目记忆目录名：<小写目录名>-<sha256(规范小写绝对
// 路径) 前 16 hex>。规范形走 ledger.CanonicalRoot 统一 Windows/macOS 大小写
// 形态（与 zb memory compact 的自动发现同一口径）。root 为空或路径无法解析
// 时返回空串。
func ProjectID(root string) string {
	canon := ledger.CanonicalRoot(root)
	if canon == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(canon))
	return filepath.Base(canon) + "-" + hex.EncodeToString(sum[:])[:16]
}

// MemoryIndexPath 返回项目根对应的 MEMORY.md 全路径（不检查文件是否存在）。
// projectRoot 解析不出 pid 时返回空串。
func MemoryIndexPath(home, projectRoot string) string {
	pid := ProjectID(projectRoot)
	if pid == "" {
		return ""
	}
	return filepath.Join(home, ".zcode", "cli", "memories", "projects", pid, "memory", "MEMORY.md")
}

// FindProjectIndex 从 start 起逐级向上找 pid 匹配且路径存在的 MEMORY.md，
// 返回 "" 表示当前目录不属于有记忆索引的 ZCode 项目——调用方必须跳过，绝不
// 无差别压缩其他项目。不校验是否为普通文件：非普通文件交给 ReadFile 报错，
// 由调用方 fail-open（hook 侧只记 stderr）。
func FindProjectIndex(home, start string) string {
	if home == "" || start == "" {
		return ""
	}
	dir, err := filepath.Abs(start)
	if err != nil {
		return ""
	}
	for {
		p := MemoryIndexPath(home, dir)
		if p != "" {
			if _, serr := os.Stat(p); serr == nil {
				return p
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "" // 文件系统根：向上到顶
		}
		dir = parent
	}
}
