// Package stale —— ZCode hook：posttool 挂点状态提醒（--event 分流，2026-10-20）。
//
// 已退役（2026-11-26，用户拍板）：挂点① UserPromptSubmit 与缓存失效提醒轨
// （--event prompt，原缺省）——install 不再注册、存量注册由 install 定点
// 清理；zb stale 子命令在 cmd/zb 保留为恒 exit 0 的兼容空壳（用户重启
// ZCode 前旧注册仍会孵化，exit 2 会直接拦下用户回合），不再进入本包。
//
// 挂点② PostToolUse（--event posttool，现缺省）：由 zb posttool 进程内调用，
// 不单独注册。每工具调用触发，跑 drift.go B3 同错漂移单轨（最近 3 条同签名
// 失败；对所有会话生效）。闲时提醒轨（kickoff/心跳/final）2026-11-27 用户
// 拍板整删——闲时与普通会话同提示不再区分，zb 不注入任何水位/时间/新开会
// 话类提醒；B2 上下文水位同日补删（见 drift.go 头注）。off_peak_tasks 票的
// 只读查询保留在 offpeak.go（guard 写入三档+statusbar 琥珀段判据，非提示）。
//
// additionalContext 单段出口（stdout 单行 JSON 协议不变）。
//
// 契约：
//
//	stdin  = hook JSON（session_id 或 sessionId 键名兼容，客户端键名形态
//	  未统一实证，两键都认）
//	stdout = 不提醒时输出空；提醒时输出单行 JSON {"additionalContext":"..."}
//	exit   = 恒 0；任何内部错误静默 fail-open（引擎对 hook 非零 exit 会
//	  throw，同 guard/hint/steer），绝不拖垮主流程。
//
// 去重状态：<数据根>/stale-state.json（与 guard-hits.jsonl/zsteer-state.json
// 同级；posttool 传 --data= db 目录，父目录即数据根，与 guard/hint 同参口径）。
// 并行度说明：仅 posttool 挂点（每工具调用触发，并行工具批次可并发进入）；
// 不加锁文件，竞态最坏多提醒一次；状态写走临时文件+rename 原子替换防半截
// JSON。
package stale

import (
	"database/sql"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"

	"zb/internal/paths"
)

// driftBusyTimeoutMs drift 只读查询锁等待上限（毫秒）。2027-01-01 2000→400：
// posttool 每工具调用都会跑本查询，等满 2s 会与同进程其余源叠加越过 5s
// 注册超时；WAL 下只读查询极少等锁，等满即放弃（drift 静默 fail-open）。
const driftBusyTimeoutMs = 400

// driftRoDSN drift 只读查询 DSN（路径转义沿用既有简式：hook 库路径不含
// 特殊 URI 字符）。
func driftRoDSN(dbPath string) string {
	return fmt.Sprintf("file:%s?mode=ro&_pragma=busy_timeout(%d)", dbPath, driftBusyTimeoutMs)
}

const (
	// dedupWindow 去重窗口：窗口内已提醒过不再重复（drift.go 同错漂移轨消费；
	// 原缓存提醒轨同窗，2026-11-26 退役）。
	dedupWindow = 60 * time.Minute
	// stateTTL 状态条目保鲜期：超龄条目保存时剪除，防状态文件无限膨胀
	//（对 60min 去重窗口有数十倍富余，剪除不影响任何活跃会话）。
	stateTTL = 30 * 24 * time.Hour
	// stateFile 去重状态文件名（放数据根）。
	stateFile = "stale-state.json"
	// eventPostTool --event 的现存取值（挂点分流，2026-10-20）：posttool 两轨
	// （闲时+漂移；水位 2026-11-27 补删）。prompt（缓存+闲时）已随缓存提醒
	// 退役（2026-11-26）；flag 本身保留——posttool 进程内调用显式传
	// --event posttool，flag 一旦不认，flag.Parse 报错即全轨静默。
	eventPostTool = "posttool"
)

func defaultDBPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".zcode", "cli", "db", "db.sqlite")
}

// defaultStatePath 去重状态归数据根（paths.DataRoot()，与 zsteer-state.json
// 同级；两机跟随 zb 自身解析，路径变化仅致首跑重新提醒一次）。
func defaultStatePath() string {
	return filepath.Join(paths.DataRoot(), stateFile)
}

// Run 是 stale 挂点入口（flag 解析 + process，恒返回 0）：现仅由 zb posttool
// 进程内调用（--event posttool）——zb stale 子命令本身是 cmd/zb 的兼容空壳，
// 不进本函数（2026-11-26 缓存提醒退役）。
func Run(args []string, stdin io.Reader, stdout io.Writer) int {
	fs := flag.NewFlagSet("stale", flag.ContinueOnError)
	// flag 错误信息丢弃：hook 的 stderr 无契约作用，解析噪声不掺入
	//（guard/hint 同款）。
	fs.SetOutput(io.Discard)
	data := fs.String("data", "", "db 目录（去重状态文件放其父=数据根；空=默认数据根）")
	dbPath := fs.String("db", "", "ZCode db.sqlite 路径（只读打开；空=~/.zcode/cli/db/db.sqlite）")
	debug := fs.Bool("debug", false, "stderr 输出诊断信息")
	// event 挂点分流（2026-10-20）：posttool=PostToolUse 漂移单轨
	//（缺省；prompt 缓存提醒与闲时提醒轨均已退役，其他取值恒静默）。
	event := fs.String("event", eventPostTool, "触发事件：posttool=漂移（缺省）")
	if err := fs.Parse(args); err != nil {
		return 0
	}
	sp := defaultStatePath()
	if *data != "" {
		// 与 guard/hint 同参口径：--data 是 db 目录，数据根取其父。
		sp = filepath.Join(filepath.Dir(*data), stateFile)
	}
	db := *dbPath
	if db == "" {
		db = defaultDBPath()
	}
	return process(stdin, stdout, os.Stderr, db, sp, *debug, *event)
}

// process 一切路径 exit 0。named return + defer recover：sqlite 纯 Go
// 转译层 panic 也兜成 0，兑现「任何内部错误静默」契约。stderr 独立成参
// 供测试捕获（仅 --debug 诊断写）。
//
// event 挂点分流（2026-10-20；缓存轨 2026-11-26、闲时提醒轨与 B2 水位轨
// 2026-11-27 退役）：posttool（缺省）跑 B3 漂移单轨；其他取值恒静默
// （posttool 之外已无注册挂点，该分支仅兜底）。任何失败→空串静默；
// stdout 仍单行 JSON。
func process(stdin io.Reader, stdout, stderr io.Writer, dbPath, statePath string, debug bool, event string) (rc int) {
	defer func() {
		if r := recover(); r != nil {
			if debug {
				fmt.Fprintf(stderr, "zb stale: panic recovered: %v\n", r)
			}
			rc = 0
		}
	}()

	logf := func(format string, a ...any) {
		if debug {
			fmt.Fprintf(stderr, "zb stale: "+format+"\n", a...)
		}
	}

	// 键名兼容：session_id 规范名优先，sessionId 兜底；两键皆空=解析面
	// 异常，静默（无会话键无判据）。
	var in map[string]any
	if err := json.NewDecoder(stdin).Decode(&in); err != nil {
		logf("decode stdin: %v", err)
		return 0
	}
	sid := ""
	if v, ok := in["session_id"].(string); ok {
		sid = v
	}
	if sid == "" {
		if v, ok := in["sessionId"].(string); ok {
			sid = v
		}
	}
	if sid == "" {
		logf("stdin has no session_id/sessionId")
		return 0
	}

	// B3 漂移轨（drift.go，2026-11-02；B2 水位与闲时提醒轨 2026-11-27 退役）
	// ：仅 posttool 挂点、对所有会话生效——漂移以「工具调用」为观察点，
	// posttool 正是语义挂点。只读句柄，db 打不开仅废弃本轨段。
	//（原轨①off-peak 提醒与原轨②stale 缓存提醒分别于 2026-11-27 /
	// 2026-11-26 退役删除。）
	msg := ""
	if event == eventPostTool {
		if db, err := sql.Open("sqlite", driftRoDSN(dbPath)); err != nil {
			logf("open db: %v", err)
		} else {
			defer db.Close()
			db.SetMaxOpenConns(1)
			msg = driftErrorMsg(db, sid, statePath, logf)
		}
	} else {
		logf("event=%s: drift track skipped (non-posttool)", event)
	}
	if msg == "" {
		return 0
	}
	out, err := json.Marshal(struct {
		AdditionalContext string `json:"additionalContext"`
	}{msg})
	if err != nil {
		logf("marshal: %v", err)
		return 0
	}
	fmt.Fprintln(stdout, string(out))
	return 0
}

// loadState 读去重状态（session_id → 上次提醒 unix ms）。文件不存在/坏
// JSON 按空状态重启（代价只是可能重复提醒一次，好于拒绝工作）；其余读
// 错误上抛（进程层 fail-open 静默兜底）。
func loadState(path string) (map[string]int64, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return map[string]int64{}, nil
		}
		return nil, err
	}
	st := map[string]int64{}
	if err := json.Unmarshal(data, &st); err != nil {
		return map[string]int64{}, nil
	}
	return st, nil
}

// saveState 剪除超龄条目后原子写（临时文件+rename，Windows 走
// MoveFileEx REPLACE_EXISTING；半截 JSON 永不落正式名）。
func saveState(path string, st map[string]int64) error {
	cutoff := time.Now().Add(-stateTTL).UnixMilli()
	for k, v := range st {
		if v < cutoff {
			delete(st, k)
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := json.Marshal(st)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	return os.Rename(tmpName, path)
}
