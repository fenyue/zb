// Package statusbar 实现 ZCode 桌面客户端输入框下方极简用量状态条的注入层。
//
// 原理（等长就地改写，参考 zcode-quota patch-zcode.py 同款法，2026-11-24 实测）：
// app.asar 内 out/renderer/index.html 在 </body> 前插入一段带标记的 loader
// <script>，同时把 <style> 块内空白压缩等量字节，文件总长一字节不变——
// asar 头部与其后所有文件的数据偏移均不受影响，ZCode 运行中也可直接写入。
// loader 只负责从 zb serve（http://127.0.0.1:<port>/api/statusbar/js）拉取
// 真正的状态条脚本，样式/逻辑更新零 asar 触碰。
//
// 不变量（领域致命项 1）：
//   - 任何写入前后 len(data)==entry.Size，写入后读回校验；
//   - 备份恒等于当前条目的原始态（不含注入标记的内容）：条目原始态时
//     install 把备份对齐为条目的逐字节副本（已是副本则不写），对齐不出
//     备份不写；条目注入态时 install 不动备份，重打（已注入态改写片段）
//     前备份缺失或与现条目大小不符即拒写（原始条目已不可再得）；
//   - 绝不 rename/重建 asar（运行中的 ZCode 锁文件）；
//   - 卸载优先按备份逐字节还原，备份 size 与现条目不符（ZCode 已升级）时
//     改用等长空白化，禁止用旧备份降级客户端；
//   - 只增删/改写自己的标记片段，不触碰其他工具的注入。
package statusbar

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
)

const (
	// RendererEntry 是 ZCode renderer 页面在 asar 内的条目路径
	//（2026-11-24 实测 C:\Program Files\ZCode\resources\app.asar）。
	RendererEntry = "out/renderer/index.html"

	// MarkerStart/MarkerEnd 包裹注入片段；State/Remove 依此识别自己的注入，
	// 不碰其他工具（zcode-quota 等）的注入行。升版本改尾号 v2。
	MarkerStart = "/*zb-statusbar:v"
	MarkerEnd   = "/*zb-statusbar:end*/"
)

// wsRe 匹配 ASCII 空白（UTF-8 续字节不可能落进 ASCII 空白类，多字节安全）。
var wsRe = regexp.MustCompile("[ \t\r\n]+")

// markerRe 匹配整个注入片段（<script> 起、</script> 止）。非贪婪到 end 标记。
var markerRe = regexp.MustCompile(`<script>/\*zb-statusbar:v\d+\*/[\s\S]*?/\*zb-statusbar:end\*/</script>`)

// ErrNotWritable 表示 asar 无写权限（本机 Program Files 需 UAC 提权）。
var ErrNotWritable = errors.New("app.asar 无写权限（Program Files 需管理员；用提权重试）")

// ErrAlreadyInjected 表示目标已含本工具注入片段（buildPatched 防重入口）。
var ErrAlreadyInjected = errors.New("已注入本状态条")

// Entry 是 asar 内单个文件的定位信息；Offset 相对数据区起点（dataStart）。
type Entry struct {
	Offset int64
	Size   int64
}

// Archive 是已解析头部索引的 asar 只读句柄（数据区偏移恒定，可重复读写条目）。
type Archive struct {
	Path      string
	dataStart int64
	entries   map[string]Entry
}

// node 是 asar 头部 JSON 的文件树节点。
type node struct {
	Files    map[string]node `json:"files"`
	Size     int64           `json:"size"`
	Offset   string          `json:"offset"`
	Unpacked bool            `json:"unpack"`
}

// Open 解析 asar 头部并建条目索引。头部约 8MB（本机实测），解析一次即可。
func Open(path string) (*Archive, error) {
	fh, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("打开 asar: %w", err)
	}
	defer fh.Close()
	var head [8]byte
	if _, err := io.ReadFull(fh, head[:]); err != nil {
		return nil, fmt.Errorf("读 asar 头: %w", err)
	}
	if binary.LittleEndian.Uint32(head[0:4]) != 4 {
		return nil, fmt.Errorf("asar 头pickle 首字段异常（非 ZCode asar？）: %d",
			binary.LittleEndian.Uint32(head[0:4]))
	}
	hdrSize := int64(binary.LittleEndian.Uint32(head[4:8]))
	if hdrSize < 16 || hdrSize > 64<<20 {
		return nil, fmt.Errorf("asar 头长度越界: %d", hdrSize)
	}
	hdrBuf := make([]byte, hdrSize)
	if _, err := io.ReadFull(fh, hdrBuf); err != nil {
		return nil, fmt.Errorf("读 asar 头体: %w", err)
	}
	jsonLen := binary.LittleEndian.Uint32(hdrBuf[4:8])
	if int(jsonLen)+8 > len(hdrBuf) {
		return nil, fmt.Errorf("asar 头 JSON 长度越界: %d", jsonLen)
	}
	var root node
	if err := json.Unmarshal(hdrBuf[8:8+jsonLen], &root); err != nil {
		return nil, fmt.Errorf("解析 asar 头 JSON: %w", err)
	}
	a := &Archive{Path: path, dataStart: 8 + hdrSize, entries: map[string]Entry{}}
	var walk func(m map[string]node, prefix string)
	walk = func(m map[string]node, prefix string) {
		for name, ch := range m {
			p := prefix + name
			if ch.Files != nil {
				walk(ch.Files, p+"/")
				continue
			}
			if ch.Unpacked || ch.Offset == "" {
				continue // unpacked 条目不在 asar 数据区内；状态条不涉及
			}
			off, err := strconv.ParseInt(ch.Offset, 10, 64)
			if err != nil {
				continue // 非法条目跳过（不影响其余索引）
			}
			a.entries[p] = Entry{Offset: off, Size: ch.Size}
		}
	}
	walk(root.Files, "")
	return a, nil
}

// Read 返回条目内容。
func (a *Archive) Read(name string) ([]byte, Entry, error) {
	e, ok := a.entries[name]
	if !ok {
		return nil, Entry{}, fmt.Errorf("asar 内无条目 %s", name)
	}
	fh, err := os.Open(a.Path)
	if err != nil {
		return nil, e, err
	}
	defer fh.Close()
	buf := make([]byte, e.Size)
	if _, err := fh.ReadAt(buf, a.dataStart+e.Offset); err != nil {
		return nil, e, fmt.Errorf("读条目 %s: %w", name, err)
	}
	return buf, e, nil
}

// Writable 探测 asar 可写性（打开即关，不写入）。
func (a *Archive) Writable() bool {
	fh, err := os.OpenFile(a.Path, os.O_RDWR, 0)
	if err != nil {
		return false
	}
	fh.Close()
	return true
}

// State 是注入态快照。
type State struct {
	Injected  bool  `json:"injected"`
	Version   int   `json:"version"` // 标记内版本号；未注入=0
	Port      int   `json:"port"`    // loader 内端口；未注入=0
	EntrySize int64 `json:"entry_size"`
	Writable  bool  `json:"writable"`
	Backup    bool  `json:"backup"` // 备份文件存在
}

// State 读取 renderer/index.html 注入态。dataRoot 用于备份存在性判定。
func (a *Archive) State(dataRoot string) (State, []byte, error) {
	html, e, err := a.Read(RendererEntry)
	if err != nil {
		return State{}, nil, err
	}
	st := State{EntrySize: e.Size, Writable: a.Writable(),
		Backup: backupExists(dataRoot, e.Size)}
	return stateOf(html, st), html, nil
}

// stateOf 从 html 推导 Injected/Version/Port。
func stateOf(html []byte, st State) State {
	m := markerRe.Find(html)
	if m == nil {
		return st
	}
	st.Injected = true
	st.Version = 1
	// loader 内 s.src="http://127.0.0.1:PORT/api/statusbar/js"
	i := bytes.Index(m, []byte(`127.0.0.1:`))
	if i >= 0 {
		rest := m[i+len(`127.0.0.1:`):]
		if j := bytes.IndexByte(rest, '/'); j > 0 {
			if p, err := strconv.Atoi(string(rest[:j])); err == nil {
				st.Port = p
			}
		}
	}
	return st
}

// Loader 生成注入片段。port 是 zb serve 端口（loader 拉 js 的唯一来源）。
// 同时写 window.__ZB_PORT__：statusbar.js 据此对齐数据端口（loader 端口
// 与 s.src 同源一致；state 端口解析取首个 "127.0.0.1:" 即 s.src，赋值段
// 不含该串不受影响）。
//
// 长期重试（2026-11-26）：首版只重试 5 次×3 秒=15 秒窗口，zb serve 晚
// 就绪即永久不挂载。n=剩余重试次数；onerror 里先自减再比间隔，所以前
// 20 次失败用 3 秒、其后 940 次用 30 秒，共 960 次约 7.85 小时后放弃；
// 设上限是为了 zb 卸载后补丁残留时不永久空转。长度必须不超过
// legacyLoaderV1（首版片段，见 patch_test.go），否则已注入机器无法原位
// 重写（等长约束下新片段只能塞进旧片段的空位）。
func Loader(port int) []byte {
	p := strconv.Itoa(port)
	return []byte(`<script>` + MarkerStart + `1*/!function r(n){var s=document.createElement("script");` +
		`window.__ZB_PORT__=` + p + `;` +
		`s.src="http://127.0.0.1:` + p + `/api/statusbar/js?t="+Date.now();` +
		`s.onerror=function(){0<n--&&setTimeout(r,939<n?3e3:3e4,n)};` +
		`document.body.appendChild(s)}(960)` + MarkerEnd + `</script>`)
}

// buildPatched 把 loader 插到 </body> 前，并从 <style> 块压缩等量空白，
// 保证输出与输入总长一字节不差。已注入时返回 ErrAlreadyInjected。
func buildPatched(html, loader []byte) ([]byte, error) {
	if markerRe.Match(html) {
		return nil, ErrAlreadyInjected
	}
	if n := bytes.Count(html, []byte("</body>")); n != 1 {
		return nil, fmt.Errorf("index.html 含 %d 个 </body>（期望 1），拒绝注入", n)
	}
	idx := bytes.Index(html, []byte("</body>"))
	injected := make([]byte, 0, len(html)+len(loader))
	injected = append(injected, html[:idx]...)
	injected = append(injected, loader...)
	injected = append(injected, html[idx:]...)
	need := len(injected) - len(html)

	s := bytes.Index(injected, []byte("<style>"))
	if s < 0 {
		return nil, errors.New("index.html 无 <style> 块（ZCode 改版？），拒绝注入")
	}
	rel := bytes.Index(injected[s:], []byte("</style>"))
	if rel < 0 {
		return nil, errors.New("index.html <style> 未闭合（ZCode 改版？），拒绝注入")
	}
	e := s + rel
	cssStart, cssEnd := s+len("<style>"), e
	compact := wsRe.ReplaceAll(injected[cssStart:cssEnd], []byte(" "))
	saved := (cssEnd - cssStart) - len(compact)
	if saved < need {
		return nil, fmt.Errorf("可压缩空白不足：loader 需 %d 字节，<style> 仅能压出 %d（ZCode 改版？）",
			need, saved)
	}
	if over := saved - need; over > 0 { // 压多了，<style> 后补回空格差额
		pad := bytes.Repeat([]byte(" "), over)
		compact = append(pad, compact...)
	}
	patched := make([]byte, 0, len(html))
	patched = append(patched, injected[:cssStart]...)
	patched = append(patched, compact...)
	patched = append(patched, injected[cssEnd:]...)
	if len(patched) != len(html) { // 不变量自检：等长失败即拒绝
		return nil, fmt.Errorf("等长断言失败: %d→%d", len(html), len(patched))
	}
	return patched, nil
}

// stripLoader 把已注入片段等长替换为空格（备份缺失/不可用时的卸载路径）。
func stripLoader(html []byte) ([]byte, bool) {
	m := markerRe.FindIndex(html)
	if m == nil {
		return html, false
	}
	out := make([]byte, len(html))
	copy(out, html)
	for i := m[0]; i < m[1]; i++ {
		out[i] = ' '
	}
	return out, true
}

// repatchInPlace 把新 loader 写进旧注入片段的空位：等长补空格，不依赖
// 二次空白压缩预算（旧片段 ≥ 新 loader 时零压缩）；装不下时回落
// 「空白化+压缩」路径。首打压掉的 <style> 空白已不可逆，此法让换端口
// 重打永久可用。
func repatchInPlace(html, loader []byte, span [2]int) ([]byte, error) {
	spanLen := span[1] - span[0]
	out := make([]byte, len(html))
	copy(out, html)
	if len(loader) <= spanLen {
		copy(out[span[0]:], loader)
		for i := span[0] + len(loader); i < span[1]; i++ {
			out[i] = ' '
		}
		return out, nil
	}
	base, _ := stripLoader(html)
	return buildPatched(base, loader)
}

// writeEntryData 把 data 原位写回条目（长度断言+读回校验+fsync）。
func (a *Archive) writeEntryData(e Entry, data []byte) error {
	if int64(len(data)) != e.Size {
		return fmt.Errorf("写入长度与条目不符: %d≠%d，已中止", len(data), e.Size)
	}
	fh, err := os.OpenFile(a.Path, os.O_RDWR, 0)
	if err != nil {
		return ErrNotWritable
	}
	defer fh.Close()
	if _, err := fh.WriteAt(data, a.dataStart+e.Offset); err != nil {
		return fmt.Errorf("写 asar 条目: %w", err)
	}
	if err := fh.Sync(); err != nil {
		return fmt.Errorf("fsync asar: %w", err)
	}
	back := make([]byte, e.Size)
	if _, err := fh.ReadAt(back, a.dataStart+e.Offset); err != nil || !bytes.Equal(back, data) {
		return fmt.Errorf("写回校验失败（读回不一致）")
	}
	return nil
}

// BackupDir 返回 <root>/statusbar 目录。root 是 zb 数据根。
func BackupDir(root string) string { return filepath.Join(root, "statusbar") }

func backupFiles(root string, size int64) (orig, meta string) {
	d := BackupDir(root)
	return filepath.Join(d, "index.html.orig"),
		filepath.Join(d, fmt.Sprintf("index.%d.meta.json", size))
}

func backupExists(root string, size int64) bool {
	orig, _ := backupFiles(root, size)
	_, err := os.Stat(orig)
	return err == nil
}

// saveBackup 让备份等于「条目原始态」的逐字节副本，只在条目处于原始态
// （不含注入标记）时调用：备份缺失或与条目字节不同才覆盖，已是副本则
// 不写（幂等）。按字节比较而非只比大小——升级后条目大小恰好相同而内容
// 不同的情况也必须刷新。旧策略「首份原始版本优先、从不覆盖」在 ZCode
// 升级后留下旧版备份：此后重打全被拒，卸载还会拿旧版回灌新客户端。
// 注入态内容绝不允许进备份（调用方 bug 的最后一道闸）。
func saveBackup(root, asarPath string, html []byte, e Entry) error {
	if markerRe.Match(html) {
		return errors.New("拒绝把注入态内容存为备份（备份只能是条目原始态）")
	}
	orig, meta := backupFiles(root, e.Size)
	if cur, err := os.ReadFile(orig); err == nil && bytes.Equal(cur, html) {
		return nil // 已是当前条目的逐字节副本
	}
	if err := os.MkdirAll(BackupDir(root), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(orig, html, 0o644); err != nil {
		return err
	}
	mj, _ := json.Marshal(map[string]any{
		"asar": asarPath, "offset": e.Offset, "size": e.Size,
	})
	return os.WriteFile(meta, mj, 0o644)
}

// loadBackup 读备份（存在且长度与现条目一致才返回）。
func loadBackup(root string, e Entry) ([]byte, bool) {
	orig, _ := backupFiles(root, e.Size)
	b, err := os.ReadFile(orig)
	if err != nil || int64(len(b)) != e.Size || markerRe.Match(b) {
		return nil, false
	}
	return b, true
}

// InstallResult 是 install 的结果分类。
type InstallResult struct {
	Changed   bool `json:"changed"`   // 本次写入了 asar
	Already   bool `json:"already"`   // 已注入且 loader 相同（未写入）
	Repatched bool `json:"repatched"` // 已注入但 loader 不同（换端口/版本），重写
}

// Install 幂等注入：未注入→插入 loader 并备份；已注入且 loader 相同→跳过；
// 已注入但 loader 不同（端口变化）→复用旧片段空位重写（等长不变，不依赖
// 二次空白预算）；旧空位装不下时回落「空白化+压缩」路径。
//
// 备份不变量：备份恒等于当前条目的原始态（不含注入标记的内容）。
// 原始态路径（未注入）靠 saveBackup 对齐——备份缺失或与条目字节不同才
// 覆盖为条目的逐字节副本，已是副本不写，对齐不出备份就不写 asar；注入
// 态路径（重打/幂等跳过）不动备份——此时空白已被压缩、原始条目再也取
// 不到，备份是唯一的还原源，重打前缺失或与现条目大小不符即拒写（判据
// 与 Remove 的还原同一个 loadBackup，不另立第二套）。校验先于可写性
// 探测与改写：必拒的操作不弹提权。
func Install(a *Archive, dataRoot string, port int) (InstallResult, error) {
	html, e, err := a.Read(RendererEntry)
	if err != nil {
		return InstallResult{}, err
	}
	loader := Loader(port)
	var res InstallResult
	var patched []byte
	if m := markerRe.FindIndex(html); m != nil {
		// 幂等判定按 loader 内容逐字节比较（曾按 Port 判等——同端口换
		// loader 内容永不重写，2026-11-25 404 路径修复被此 bug 吞掉的实锤）。
		if bytes.Equal(html[m[0]:m[1]], loader) {
			return InstallResult{Already: true}, nil
		}
		if _, ok := loadBackup(dataRoot, e); !ok {
			return InstallResult{Repatched: true}, errBackupUnusable(dataRoot, e)
		}
		span := [2]int{m[0], m[1]}
		patched, err = repatchInPlace(html, loader, span)
		res.Repatched = true
	} else {
		patched, err = buildPatched(html, loader)
	}
	if err != nil {
		return res, err
	}
	if !a.Writable() {
		return res, ErrNotWritable
	}
	if !res.Repatched { // 条目原始态：备份对齐到当前条目（已是副本则不写）
		if err := saveBackup(dataRoot, a.Path, html, e); err != nil {
			return res, fmt.Errorf("备份失败（未写入）: %w", err)
		}
	}
	if err := a.writeEntryData(e, patched); err != nil {
		return res, err
	}
	res.Changed = true
	return res, nil
}

// errBackupUnusable 是重打前备份校验未过的拒写错误：点明备份路径与补救
// 办法。补救按事实写——条目已是注入态，原始 index.html 再也取不到，install
// 在注入态下也不动备份，所以必须先让 asar 回到原始态：取回与当前客户端
// 同版本的原始文件（重装 ZCode 能否换回原始文件未核验，文案里只作备选，
// 不作断言）。回到原始态后 install 会把备份刷新为条目的逐字节副本，不必
// 手动清理旧备份。remove 的空白化不作补救办法：它只把片段换成空格，不清
// <style> 内首压掉的空白，之后的 install 要再压出 loader 长度的空白——
// 合成样本实测报「可压缩空白不足」（首压后仅余 110 < loader 288），真实
// 页面的空白余量未核验。
func errBackupUnusable(dataRoot string, e Entry) error {
	orig, _ := backupFiles(dataRoot, e.Size)
	return fmt.Errorf("重打被拒（未写入）: asar 已是注入态，原始 index.html 只能靠备份还原，"+
		"而备份 %s 缺失，或与当前条目（%d 字节）不是同一版本（大小对不上）。\n"+
		"补救：取回与当前客户端同版本的原始 app.asar（从同版本安装包或同版本机器；"+
		"或试重装 ZCode），再执行 zb statusbar install"+
		"——条目处于原始态时会把备份刷新为该条目的逐字节副本。"+
		"在此之前现有注入片段保持原样", orig, e.Size)
}

// RemoveResult 是 remove 的结果分类。
type RemoveResult struct {
	Changed  bool `json:"changed"`
	NotFound bool `json:"not_found"` // 本来就没注入
	Restored bool `json:"restored"`  // 按备份逐字节还原
	Blanked  bool `json:"blanked"`   // 备份不可用，等长空白化
}

// Remove 幂等卸载：备份 size 与现条目一致→逐字节还原（最干净）；
// 否则注入片段等长空白化；ZCode 已升级（条目里无标记）→ not_found。
func Remove(a *Archive, dataRoot string) (RemoveResult, error) {
	html, e, err := a.Read(RendererEntry)
	if err != nil {
		return RemoveResult{}, err
	}
	if !markerRe.Match(html) {
		return RemoveResult{NotFound: true}, nil
	}
	if !a.Writable() {
		return RemoveResult{}, ErrNotWritable
	}
	var res RemoveResult
	if bak, ok := loadBackup(dataRoot, e); ok {
		if err := a.writeEntryData(e, bak); err != nil {
			return res, err
		}
		res.Changed, res.Restored = true, true
		return res, nil
	}
	stripped, ok := stripLoader(html)
	if !ok {
		return RemoveResult{NotFound: true}, nil
	}
	if err := a.writeEntryData(e, stripped); err != nil {
		return res, err
	}
	res.Changed, res.Blanked = true, true
	return res, nil
}

// DefaultAsarPath 按平台返回常见安装位置的 app.asar（首个存在者）。
func DefaultAsarPath() string {
	var cands []string
	if runtime.GOOS == "windows" {
		if la := os.Getenv("LOCALAPPDATA"); la != "" {
			cands = append(cands, filepath.Join(la, "Programs", "ZCode", "resources", "app.asar"))
		}
		for _, env := range []string{"PROGRAMFILES", "PROGRAMFILES(X86)"} {
			if v := os.Getenv(env); v != "" {
				cands = append(cands, filepath.Join(v, "ZCode", "resources", "app.asar"))
			}
		}
	} else if runtime.GOOS == "darwin" {
		cands = append(cands, "/Applications/ZCode.app/Contents/Resources/app.asar")
	}
	for _, c := range cands {
		if st, err := os.Stat(c); err == nil && !st.IsDir() {
			return c
		}
	}
	return ""
}
