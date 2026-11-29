// Package paths 解析 zb 数据根（权威数据位置）与其下子目录的缺省路径。
//
// 数据根规则（用户裁决，2026-09-11；2026-11-11 防劫持收紧）：
//   - Windows：按字母序 D: E: F: ... Z: 两轮扫描——第一轮找 <盘>:\.zcode_data
//     已存在的盘（存量数据优先，无数据的后现盘如虚拟光驱不得劫持）；全无
//     存量时第二轮取第一个存在的盘根（新机初始化）；全部不存在 →
//     ~/.zcode_data（避免数据落系统盘）；
//   - darwin/linux：~/.zcode_data。
//
// 数据根下目录规划（EnsureTree 首次自动创建，权限 0755）：
//
//	db/     zkb-index.db + zkb-content.db + changelog.jsonl（--data 缺省值）
//	backup/ rebuild .bak 留档 / 快照目标
//
// 盘符列表经 DefaultDriveRoots 包级变量注入（单测替换为假盘根，禁写真盘）。
package paths

import (
	"os"
	"path/filepath"
	"runtime"
)

// DataDirName 是数据根目录名。
const DataDirName = ".zcode_data"

// DefaultDriveRoots 是 Windows 缺省盘根探测列表（D:\..Z:\ 按字母序）；
// 其他平台为 nil（直接走 home 回退）。测试可整体替换为假路径。
var DefaultDriveRoots = defaultDriveRoots()

func defaultDriveRoots() []string {
	if runtime.GOOS != "windows" {
		return nil
	}
	roots := make([]string, 0, 23)
	for c := 'D'; c <= 'Z'; c++ {
		// 显式带冒号+分隔符："D:" 是盘相对路径，filepath.Join("D:", x) 不补分隔符。
		roots = append(roots, string(c)+":"+string(os.PathSeparator))
	}
	return roots
}

// DataRootWith 依候选盘根列表计算数据根，两轮扫描：
//   - 第一轮：找 <盘根>/.zcode_data 已存在（且是目录）的盘，首个命中胜出——
//     存量数据全局优先。无数据的后现盘（虚拟光驱/新插盘）不得劫持既有
//     数据根（2026-11-11 实锤：挂载 VC6 ISO 出现 D: 盘符，旧口径按「首个
//     存在的盘」把数据根解析到无库的 D 盘，doctor FAIL+冷启动空库风险）；
//   - 第二轮：全无存量数据根时，首个存在（且是目录）的盘根胜出——新机
//     初始化路径，行为与旧口径一致。
//
// 列表为空或全部不存在 → <home>/.zcode_data。
// driveRoots 可注入（单测用 t.TempDir 模拟存在的盘，避免写真盘符根）。
func DataRootWith(driveRoots []string, home string) string {
	for _, r := range driveRoots {
		if fi, err := os.Stat(filepath.Join(r, DataDirName)); err == nil && fi.IsDir() {
			return filepath.Join(r, DataDirName)
		}
	}
	for _, r := range driveRoots {
		if fi, err := os.Stat(r); err == nil && fi.IsDir() {
			return filepath.Join(r, DataDirName)
		}
	}
	return filepath.Join(home, DataDirName)
}

// DataRoot 返回本机数据根（只计算路径，不创建目录——创建见 EnsureTree）。
func DataRoot() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return DataDirName // UserHomeDir 失败的兜底：相对当前目录
	}
	return DataRootWith(DefaultDriveRoots, home)
}

// DBDir 是 --data 的缺省值（双库+changelog 所在）。
func DBDir() string { return filepath.Join(DataRoot(), "db") }

// BackupDir 是 rebuild .bak 留档 / 快照目标。
func BackupDir() string { return filepath.Join(DataRoot(), "backup") }

// EnsureTreeAt 在 root 下创建 db/ backup/（幂等，0755；export/ 已随
// zb export 退役于 2026-11-13 移除，存量目录不清理不阻碍运行）。
func EnsureTreeAt(root string) error {
	for _, d := range []string{"db", "backup"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			return err
		}
	}
	return nil
}

// EnsureTree 在缺省数据根下创建两目录（首次装机/迁移前调用）。
func EnsureTree() error { return EnsureTreeAt(DataRoot()) }
