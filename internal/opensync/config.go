// Package opensync 实现 zb opensync 子命令：开源脱敏仓的配置加载（发现、
// 分层、校验）、脱敏检查（密钥形态、词表、配置模式、按行豁免）、git 调用
// 封装与推送（换路推送、测试、提交、远端核验）。
package opensync

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
)

const (
	// EnvConfigPath 显式配置文件路径（低于 --config，高于向上查找）。
	EnvConfigPath = "ZB_OPENSYNC_CONFIG"
	// EnvOpenRepo 覆盖 open_repo。
	EnvOpenRepo = "ZB_OPENSYNC_OPEN_REPO"
	// EnvProxy 覆盖 proxy。
	EnvProxy = "ZB_OPENSYNC_PROXY"
	// EnvSSHKey 覆盖 credentials.ssh_key。
	EnvSSHKey = "ZB_OPENSYNC_SSH_KEY"

	discoverConfigRel = "ops/opensync.json"
	localConfigName   = "opensync.local.json"

	defaultOpenRemote     = "origin"
	defaultOpenBranch     = "main"
	defaultPushTimeoutSec = 60
	defaultTestTimeoutSec = 900
	defaultSSHProgram     = "ssh"
)

// defaultStrategies 缺省推送策略序列（顺序即后续 push 的执行顺序）。
func defaultStrategies() []string {
	return []string{"direct", "proxy", "ssh"}
}

// ExtraPattern 配置里的附加正则规则：Pattern 为 Go 正则，Why 为规则名。
type ExtraPattern struct {
	Pattern string `json:"pattern"`
	Why     string `json:"why"`
}

// AcceptedHit 已接受既有命中豁免条目：Path 为开源仓内相对路径，Pattern 为
// 匹配同一行内容的正则（Why 为接受原因）。命中只豁免词表/配置模式，密钥形态
// 命中永不豁免。
type AcceptedHit struct {
	Path    string `json:"path"`
	Pattern string `json:"pattern"`
	Why     string `json:"why"`
}

// Credentials 凭据配置（ssh_key 为相对路径或 ~/ 开头，加载后已解析；
// ssh_program 为 ssh 程序名或路径，默认 ssh，不解析相对路径）。
type Credentials struct {
	SSHKey     string `json:"ssh_key"`
	SSHProgram string `json:"ssh_program"`
}

// SyncConfig 等价同步（zb opensync sync）配置。Exclude 为生效的导出边界
// 排除表：条目以 / 结尾=目录前缀（匹配该目录自身与其中文件），否则=整路径
// 精确匹配；配置里给定 sync.exclude 时整体替换内置默认表（空数组=不排除）。
type SyncConfig struct {
	Exclude []string `json:"exclude,omitempty"`
}

// Config 是 opensync 的最终有效配置（底配置 ← opensync.local.json ← 环境
// 变量覆盖后，按字段合并并完成路径解析与校验）。路径字段已解析为可用的
// 绝对路径；skip_paths 归一化为仓库内斜杠相对路径。
type Config struct {
	OpenRepo       string         `json:"open_repo"`
	OpenRemote     string         `json:"open_remote"`
	OpenBranch     string         `json:"open_branch"`
	SSHPushURL     string         `json:"ssh_push_url"`
	TestCmd        string         `json:"test_cmd"`
	WordsFiles     []string       `json:"words_files"`
	ExtraPatterns  []ExtraPattern `json:"extra_patterns"`
	AcceptedHits   []AcceptedHit  `json:"accepted_hits"`
	SkipPaths      []string       `json:"skip_paths"`
	Strategies     []string       `json:"strategies"`
	PushTimeoutSec int            `json:"push_timeout_sec"`
	TestTimeoutSec int            `json:"test_timeout_sec"`
	Proxy          string         `json:"proxy"`
	Credentials    Credentials    `json:"credentials"`
	PushNoVerify   bool           `json:"push_no_verify"`
	Gofmt          bool           `json:"gofmt"`
	Sync           SyncConfig     `json:"sync"`

	// ConfigPath / ConfigDir 是实际生效的底配置文件路径与其所在目录
	// （相对路径字段的解析基准），不参与 JSON 往返。
	ConfigPath string `json:"-"`
	ConfigDir  string `json:"-"`

	words            []WordRule
	compiledPatterns []compiledPattern
	acceptedHits     []compiledAcceptedHit
}

// compiledPattern 已编译的附加模式规则。
type compiledPattern struct {
	re   *regexp.Regexp
	rule string
}

// compiledAcceptedHit 已编译并归一化路径的豁免规则。
type compiledAcceptedHit struct {
	path string
	re   *regexp.Regexp
}

// credentialsLayer 单层配置里的 credentials（指针区分「未出现」与空值）。
type credentialsLayer struct {
	SSHKey     *string `json:"ssh_key"`
	SSHProgram *string `json:"ssh_program"`
}

// configLayer 单层 JSON 配置：指针字段用于区分「未出现」与零值，实现按
// 字段覆盖；与 Config 使用同一组 json 标签，DisallowUnknownFields 生效。
type configLayer struct {
	OpenRepo       *string           `json:"open_repo"`
	OpenRemote     *string           `json:"open_remote"`
	OpenBranch     *string           `json:"open_branch"`
	SSHPushURL     *string           `json:"ssh_push_url"`
	TestCmd        *string           `json:"test_cmd"`
	WordsFiles     *[]string         `json:"words_files"`
	ExtraPatterns  *[]ExtraPattern   `json:"extra_patterns"`
	AcceptedHits   *[]AcceptedHit    `json:"accepted_hits"`
	SkipPaths      *[]string         `json:"skip_paths"`
	Strategies     *[]string         `json:"strategies"`
	PushTimeoutSec *int              `json:"push_timeout_sec"`
	TestTimeoutSec *int              `json:"test_timeout_sec"`
	Proxy          *string           `json:"proxy"`
	Credentials    *credentialsLayer `json:"credentials"`
	PushNoVerify   *bool             `json:"push_no_verify"`
	Gofmt          *bool             `json:"gofmt"`
	Sync           *syncLayer        `json:"sync"`
}

// syncLayer 单层配置里的 sync 对象（Exclude 指针区分「未出现」与空数组）。
type syncLayer struct {
	Exclude *[]string `json:"exclude"`
}

// DiscoverConfigPath 按契约顺序确定底配置文件路径：explicit（--config）→
// 环境变量 ZB_OPENSYNC_CONFIG → 从当前目录逐级向上找 ops/opensync.json。
// 都没有则报错，不猜。
func DiscoverConfigPath(explicit string) (string, error) {
	cand := strings.TrimSpace(explicit)
	if cand == "" {
		cand = strings.TrimSpace(os.Getenv(EnvConfigPath))
	}
	if cand != "" {
		abs, err := filepath.Abs(cand)
		if err != nil {
			return "", fmt.Errorf("解析配置文件路径 %s: %w", cand, err)
		}
		return abs, nil
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("取当前目录以查找配置: %w", err)
	}
	dir := cwd
	for {
		cand = filepath.Join(dir, filepath.FromSlash(discoverConfigRel))
		info, statErr := os.Stat(cand)
		if statErr == nil {
			if info.IsDir() {
				return "", fmt.Errorf("配置路径是目录: %s", cand)
			}
			abs, err := filepath.Abs(cand)
			if err != nil {
				return "", fmt.Errorf("解析配置文件路径 %s: %w", cand, err)
			}
			return abs, nil
		}
		if !errors.Is(statErr, os.ErrNotExist) {
			return "", fmt.Errorf("检查配置 %s: %w", cand, statErr)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return "", fmt.Errorf("未找到 opensync 配置：请用 --config、环境变量 %s，或在项目内提供 %s", EnvConfigPath, discoverConfigRel)
}

// readConfigLayer 读单层配置：DisallowUnknownFields 拒绝拼错的键，且拒绝
// 文件末尾多余的 JSON 内容（防止静默忽略半份配置）。
func readConfigLayer(cfgPath string) (configLayer, error) {
	var layer configLayer
	data, err := os.ReadFile(cfgPath)
	if err != nil {
		return layer, fmt.Errorf("读取配置 %s: %w", cfgPath, err)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&layer); err != nil {
		return layer, fmt.Errorf("解析配置 %s: %w", cfgPath, err)
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			err = errors.New("存在多余的 JSON 内容")
		}
		return layer, fmt.Errorf("解析配置 %s: %w", cfgPath, err)
	}
	return layer, nil
}

// merge 把 src 中出现的字段覆盖到 dst（按字段覆盖；slice 整体替换并拷贝）。
func (dst *configLayer) merge(src configLayer) {
	if src.OpenRepo != nil {
		v := *src.OpenRepo
		dst.OpenRepo = &v
	}
	if src.OpenRemote != nil {
		v := *src.OpenRemote
		dst.OpenRemote = &v
	}
	if src.OpenBranch != nil {
		v := *src.OpenBranch
		dst.OpenBranch = &v
	}
	if src.SSHPushURL != nil {
		v := *src.SSHPushURL
		dst.SSHPushURL = &v
	}
	if src.TestCmd != nil {
		v := *src.TestCmd
		dst.TestCmd = &v
	}
	if src.WordsFiles != nil {
		v := append([]string(nil), (*src.WordsFiles)...)
		dst.WordsFiles = &v
	}
	if src.ExtraPatterns != nil {
		v := append([]ExtraPattern(nil), (*src.ExtraPatterns)...)
		dst.ExtraPatterns = &v
	}
	if src.AcceptedHits != nil {
		v := append([]AcceptedHit(nil), (*src.AcceptedHits)...)
		dst.AcceptedHits = &v
	}
	if src.SkipPaths != nil {
		v := append([]string(nil), (*src.SkipPaths)...)
		dst.SkipPaths = &v
	}
	if src.Strategies != nil {
		v := append([]string(nil), (*src.Strategies)...)
		dst.Strategies = &v
	}
	if src.PushTimeoutSec != nil {
		v := *src.PushTimeoutSec
		dst.PushTimeoutSec = &v
	}
	if src.TestTimeoutSec != nil {
		v := *src.TestTimeoutSec
		dst.TestTimeoutSec = &v
	}
	if src.Proxy != nil {
		v := *src.Proxy
		dst.Proxy = &v
	}
	if src.Credentials != nil {
		if dst.Credentials == nil {
			dst.Credentials = &credentialsLayer{}
		}
		if src.Credentials.SSHKey != nil {
			v := *src.Credentials.SSHKey
			dst.Credentials.SSHKey = &v
		}
		if src.Credentials.SSHProgram != nil {
			v := *src.Credentials.SSHProgram
			dst.Credentials.SSHProgram = &v
		}
	}
	if src.PushNoVerify != nil {
		v := *src.PushNoVerify
		dst.PushNoVerify = &v
	}
	if src.Gofmt != nil {
		v := *src.Gofmt
		dst.Gofmt = &v
	}
	if src.Sync != nil {
		if dst.Sync == nil {
			dst.Sync = &syncLayer{}
		}
		if src.Sync.Exclude != nil {
			v := append([]string(nil), (*src.Sync.Exclude)...)
			dst.Sync.Exclude = &v
		}
	}
}

// LoadConfig 发现并加载配置：底配置 ← 同目录 opensync.local.json（存在才
// 读）← 环境变量覆盖，随后解析路径字段并做全部校验（含读取词表与确认
// open_repo 是 git 仓库根目录）。explicitPath 为 --config 传入值（空=按
// 发现顺序）。所有校验失败均返回错误（由调用方映射退出码 1）。
func LoadConfig(ctx context.Context, explicitPath string) (*Config, error) {
	cfgPath, err := DiscoverConfigPath(explicitPath)
	if err != nil {
		return nil, err
	}
	base, err := readConfigLayer(cfgPath)
	if err != nil {
		return nil, err
	}
	var merged configLayer
	merged.merge(base)
	cfgDir := filepath.Dir(cfgPath)
	localPath := filepath.Join(cfgDir, localConfigName)
	if info, statErr := os.Stat(localPath); statErr == nil {
		if info.IsDir() {
			return nil, fmt.Errorf("本地覆盖配置是目录: %s", localPath)
		}
		local, err := readConfigLayer(localPath)
		if err != nil {
			return nil, err
		}
		merged.merge(local)
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return nil, fmt.Errorf("检查本地覆盖配置 %s: %w", localPath, statErr)
	}
	if v := strings.TrimSpace(os.Getenv(EnvOpenRepo)); v != "" {
		merged.OpenRepo = &v
	}
	if v := strings.TrimSpace(os.Getenv(EnvProxy)); v != "" {
		merged.Proxy = &v
	}
	if v := strings.TrimSpace(os.Getenv(EnvSSHKey)); v != "" {
		if merged.Credentials == nil {
			merged.Credentials = &credentialsLayer{}
		}
		merged.Credentials.SSHKey = &v
	}
	cfg, err := buildConfig(merged, cfgPath, cfgDir)
	if err != nil {
		return nil, err
	}
	if err := validateRepo(ctx, cfg); err != nil {
		return nil, err
	}
	return cfg, nil
}

// buildConfig 从合并后的层构造最终 Config：默认值、路径解析、词表加载、
// 正则编译与全部字段校验。
func buildConfig(merged configLayer, cfgPath, cfgDir string) (*Config, error) {
	cfg := &Config{
		ConfigPath: cfgPath,
		ConfigDir:  cfgDir,
	}
	if merged.OpenRepo == nil || strings.TrimSpace(*merged.OpenRepo) == "" {
		return nil, errors.New("配置缺少必填字段 open_repo")
	}
	repo, err := resolveConfigPath(cfgDir, *merged.OpenRepo, "open_repo")
	if err != nil {
		return nil, err
	}
	cfg.OpenRepo = repo

	cfg.OpenRemote = defaultOpenRemote
	if merged.OpenRemote != nil && strings.TrimSpace(*merged.OpenRemote) != "" {
		cfg.OpenRemote = strings.TrimSpace(*merged.OpenRemote)
	}
	cfg.OpenBranch = defaultOpenBranch
	if merged.OpenBranch != nil && strings.TrimSpace(*merged.OpenBranch) != "" {
		cfg.OpenBranch = strings.TrimSpace(*merged.OpenBranch)
	}
	if merged.SSHPushURL != nil {
		cfg.SSHPushURL = *merged.SSHPushURL
	}
	if merged.TestCmd != nil {
		cfg.TestCmd = *merged.TestCmd
	}
	if merged.Proxy != nil {
		cfg.Proxy = *merged.Proxy
	}

	var wordsRaw []string
	if merged.WordsFiles != nil {
		wordsRaw = *merged.WordsFiles
	}
	if len(wordsRaw) == 0 {
		return nil, errors.New("配置 words_files 为空：没有词表就等于没检查")
	}
	cfg.WordsFiles = make([]string, 0, len(wordsRaw))
	for i, w := range wordsRaw {
		resolved, err := resolveConfigPath(cfgDir, w, fmt.Sprintf("words_files[%d]", i))
		if err != nil {
			return nil, err
		}
		cfg.WordsFiles = append(cfg.WordsFiles, resolved)
	}
	words, err := LoadWords(cfg.WordsFiles)
	if err != nil {
		return nil, err
	}
	cfg.words = words

	if merged.ExtraPatterns != nil {
		cfg.ExtraPatterns = append([]ExtraPattern(nil), (*merged.ExtraPatterns)...)
	}
	for i, p := range cfg.ExtraPatterns {
		if strings.TrimSpace(p.Pattern) == "" {
			return nil, fmt.Errorf("extra_patterns[%d].pattern 不能为空", i)
		}
		re, err := regexp.Compile(p.Pattern)
		if err != nil {
			return nil, fmt.Errorf("extra_patterns[%d] 正则编译失败 %q: %w", i, p.Pattern, err)
		}
		rule := p.Why
		if rule == "" {
			rule = p.Pattern
		}
		cfg.compiledPatterns = append(cfg.compiledPatterns, compiledPattern{re: re, rule: rule})
	}

	if merged.AcceptedHits != nil {
		cfg.AcceptedHits = make([]AcceptedHit, 0, len(*merged.AcceptedHits))
		for i, a := range *merged.AcceptedHits {
			normPath, err := normalizeAcceptedPath(a.Path)
			if err != nil {
				return nil, fmt.Errorf("accepted_hits[%d].path: %w", i, err)
			}
			if strings.TrimSpace(a.Pattern) == "" {
				return nil, fmt.Errorf("accepted_hits[%d].pattern 不能为空", i)
			}
			re, err := regexp.Compile(a.Pattern)
			if err != nil {
				return nil, fmt.Errorf("accepted_hits[%d] 正则编译失败 %q: %w", i, a.Pattern, err)
			}
			if re.MatchString("") {
				return nil, fmt.Errorf("accepted_hits[%d].pattern 能匹配空串（会整文件关掉检查），拒绝: %q", i, a.Pattern)
			}
			if acceptedPatternOverbroad(a.Pattern, re) {
				return nil, fmt.Errorf("accepted_hits[%d].pattern 过宽（能匹配单个字母、数字、空格、换行、汉字、标点与常见单词等探针短串，会整文件关掉检查），拒绝: %q", i, a.Pattern)
			}
			cfg.AcceptedHits = append(cfg.AcceptedHits, AcceptedHit{
				Path:    normPath,
				Pattern: a.Pattern,
				Why:     a.Why,
			})
			cfg.acceptedHits = append(cfg.acceptedHits, compiledAcceptedHit{path: normPath, re: re})
		}
	}

	if merged.SkipPaths != nil {
		cfg.SkipPaths = make([]string, 0, len(*merged.SkipPaths))
		for i, raw := range *merged.SkipPaths {
			norm, err := normalizeSkipPath(raw)
			if err != nil {
				return nil, fmt.Errorf("skip_paths[%d]: %w", i, err)
			}
			cfg.SkipPaths = append(cfg.SkipPaths, norm)
		}
	}

	strategies := defaultStrategies()
	if merged.Strategies != nil && len(*merged.Strategies) > 0 {
		strategies = append([]string(nil), (*merged.Strategies)...)
	}
	seen := make(map[string]bool, len(strategies))
	for _, s := range strategies {
		switch s {
		case "direct", "proxy", "ssh":
		default:
			return nil, fmt.Errorf("strategies 含未知策略 %q（允许 direct/proxy/ssh）", s)
		}
		if seen[s] {
			return nil, fmt.Errorf("strategies 存在重复策略 %q", s)
		}
		seen[s] = true
	}
	cfg.Strategies = strategies

	cfg.PushTimeoutSec = defaultPushTimeoutSec
	if merged.PushTimeoutSec != nil {
		if *merged.PushTimeoutSec < 0 {
			return nil, fmt.Errorf("push_timeout_sec 不能为负: %d", *merged.PushTimeoutSec)
		}
		if *merged.PushTimeoutSec > 0 {
			cfg.PushTimeoutSec = *merged.PushTimeoutSec
		}
	}

	cfg.TestTimeoutSec = defaultTestTimeoutSec
	if merged.TestTimeoutSec != nil {
		if *merged.TestTimeoutSec < 0 {
			return nil, fmt.Errorf("test_timeout_sec 不能为负: %d", *merged.TestTimeoutSec)
		}
		if *merged.TestTimeoutSec > 0 {
			cfg.TestTimeoutSec = *merged.TestTimeoutSec
		}
	}

	cfg.PushNoVerify = merged.PushNoVerify != nil && *merged.PushNoVerify
	cfg.Gofmt = merged.Gofmt != nil && *merged.Gofmt
	// 跳过钩子后本地至少要有测试关卡：未配置 test_cmd 又未开启 gofmt 时拒绝，
	// 避免 push_no_verify 配合 --skip-tests 让一次推送不经任何本地检查。
	if cfg.PushNoVerify && strings.TrimSpace(cfg.TestCmd) == "" && !cfg.Gofmt {
		return nil, errors.New("配置 push_no_verify 为 true 但 test_cmd 为空且 gofmt 未开启：跳过钩子后本地没有任何测试关卡")
	}

	if merged.Sync != nil && merged.Sync.Exclude != nil {
		rawExclude := *merged.Sync.Exclude
		cfg.Sync.Exclude = make([]string, 0, len(rawExclude))
		for i, raw := range rawExclude {
			norm, err := normalizeSyncExclude(raw)
			if err != nil {
				return nil, fmt.Errorf("sync.exclude[%d]: %w", i, err)
			}
			cfg.Sync.Exclude = append(cfg.Sync.Exclude, norm)
		}
	} else {
		cfg.Sync.Exclude = defaultSyncExclude()
	}

	if merged.Credentials != nil && merged.Credentials.SSHKey != nil && strings.TrimSpace(*merged.Credentials.SSHKey) != "" {
		key, err := resolveConfigPath(cfgDir, *merged.Credentials.SSHKey, "credentials.ssh_key")
		if err != nil {
			return nil, err
		}
		cfg.Credentials.SSHKey = key
	}
	cfg.Credentials.SSHProgram = defaultSSHProgram
	if merged.Credentials != nil && merged.Credentials.SSHProgram != nil && strings.TrimSpace(*merged.Credentials.SSHProgram) != "" {
		prog := strings.TrimSpace(*merged.Credentials.SSHProgram)
		if strings.ContainsAny(prog, "\"\r\n") {
			return nil, fmt.Errorf("credentials.ssh_program 含非法字符: %q", prog)
		}
		cfg.Credentials.SSHProgram = prog
	}
	return cfg, nil
}

// resolveConfigPath 解析配置路径字段：允许 ~/（或 ~\）开头按家目录展开，
// 否则必须是相对路径（相对配置文件所在目录）；绝对路径或盘符一律拒绝。
func resolveConfigPath(baseDir, raw, field string) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return "", fmt.Errorf("%s 路径不能为空", field)
	}
	if raw == "~" || strings.HasPrefix(raw, "~/") || strings.HasPrefix(raw, `~\`) {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("%s 展开 ~ 失败: %w", field, err)
		}
		if strings.TrimSpace(home) == "" {
			return "", fmt.Errorf("%s 展开 ~ 失败: 无法确定家目录", field)
		}
		if raw == "~" {
			return filepath.Clean(home), nil
		}
		rest := strings.ReplaceAll(raw[2:], `\`, "/")
		return filepath.Clean(filepath.Join(home, filepath.FromSlash(rest))), nil
	}
	if isAbsOrDrivePath(raw) {
		return "", fmt.Errorf("%s 不能用绝对路径或盘符: %s", field, raw)
	}
	return filepath.Clean(filepath.Join(baseDir, filepath.FromSlash(raw))), nil
}

// isAbsOrDrivePath 判定路径是否绝对路径或带盘符（以 / 或 \ 开头，或形如
// C: 的盘符形态；双平台统一按此口径拒绝，不依赖宿主平台语义）。
func isAbsOrDrivePath(p string) bool {
	if p == "" {
		return false
	}
	if strings.HasPrefix(p, "/") || strings.HasPrefix(p, `\`) {
		return true
	}
	if len(p) >= 2 && p[1] == ':' {
		c := p[0]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') {
			return true
		}
	}
	if filepath.IsAbs(p) || filepath.VolumeName(p) != "" {
		return true
	}
	return false
}

// acceptedBroadProbes 过宽豁免探针：覆盖单个字母、单个数字、空格、换行、
// 汉字、标点与常见单词。一条 pattern 若全部命中，等同于把整个文件豁免。
var acceptedBroadProbes = []string{"a", "1", " ", "\n", "汉", ".", "config"}

// acceptedPatternOverbroad 判定 accepted_hits 的 pattern 是否过宽。逐行扫描
// 时行内不含换行，`.` 已覆盖整行任意字符，因此换行探针用 dot-all 变体探测
// （否则 .+ 会因 . 不匹配换行而漏检）；显式排除换行的规则（如 [^\n]+）同样
// 覆盖全部非空行，其余探针全中也判过宽。
func acceptedPatternOverbroad(pattern string, re *regexp.Regexp) bool {
	dotAll, err := regexp.Compile("(?s)" + pattern)
	if err != nil {
		dotAll = re
	}
	for _, probe := range acceptedBroadProbes {
		if probe != "\n" {
			if !re.MatchString(probe) {
				return false
			}
			continue
		}
		if dotAll.MatchString(probe) {
			continue
		}
		// 换行探针未中：若其余探针全中（如 [^\n]+），按单行语义仍是过宽。
		allOther := true
		for _, other := range acceptedBroadProbes {
			if other == "\n" {
				continue
			}
			if !re.MatchString(other) {
				allOther = false
				break
			}
		}
		return allOther
	}
	return true
}

// normalizeSkipPath 校验并归一化 skip_paths 条目：必须是开源仓内相对路径，
// 不得是绝对路径或含 ..；统一为斜杠形态并去尾斜杠（前缀匹配用）。
func normalizeSkipPath(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", errors.New("skip_paths 条目不能为空")
	}
	if isAbsOrDrivePath(s) {
		return "", fmt.Errorf("skip_paths 必须是开源仓内相对路径（不能绝对路径或盘符）: %s", raw)
	}
	slashed := strings.ReplaceAll(s, `\`, "/")
	for _, seg := range strings.Split(slashed, "/") {
		if seg == ".." {
			return "", fmt.Errorf("skip_paths 不能包含 ..: %s", raw)
		}
	}
	cleaned := path.Clean(slashed)
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", fmt.Errorf("skip_paths 不能包含 ..: %s", raw)
	}
	if cleaned == "." {
		return "", fmt.Errorf("skip_paths 不能指向仓库根本身: %s", raw)
	}
	return cleaned, nil
}

// skippedByPath 报告仓库相对路径 rel 是否落在 skip_paths 前缀下（目录
// 边界精确：skip 条目 "tmp" 命中 "tmp/x" 与自身，不误命中 "tmpx"）。
func skippedByPath(rel string, skipPaths []string) bool {
	for _, s := range skipPaths {
		if s == "" {
			continue
		}
		if rel == s || strings.HasPrefix(rel, s+"/") {
			return true
		}
	}
	return false
}

// defaultSyncExclude 内置导出边界排除表（docs/OPENSOURCE-SYNC.md 第一节的
// 全部条目：个人配置/文档/脚本/工具/任务/数据/密钥/临时目录与仓库自身元数据）。
// 条目以 / 结尾表示目录前缀，其余为整路径精确匹配；配置 sync.exclude 给定时
// 整体替换本表。
func defaultSyncExclude() []string {
	return []string{
		"task/",
		"docs/",
		"AGENTS.md",
		"README.md",
		"LEDGER.md",
		"MEMORY.md",
		"ops/",
		"data/",
		"deliver/",
		"secret/",
		"tmp/",
		".zcode/",
		".agents/",
		".github/",
		".gitignore",
		"scripts/portable_pack.py",
		"scripts/portable-template/",
		"tools/vmagent/",
	}
}

// normalizeSyncExclude 校验并归一化 sync.exclude 条目：必须是仓库内相对路径，
// 不得为绝对路径、盘符或含 ..；统一斜杠并保留条目末尾的 /（目录前缀语义）。
func normalizeSyncExclude(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", errors.New("条目不能为空")
	}
	if isAbsOrDrivePath(s) {
		return "", fmt.Errorf("必须是仓库内相对路径（不能绝对路径或盘符）: %s", raw)
	}
	slashed := strings.ReplaceAll(s, `\`, "/")
	for _, seg := range strings.Split(slashed, "/") {
		if seg == ".." {
			return "", fmt.Errorf("不能包含 ..: %s", raw)
		}
	}
	isDir := strings.HasSuffix(slashed, "/")
	cleaned := path.Clean(slashed)
	if cleaned == "." {
		return "", fmt.Errorf("不能指向仓库根本身: %s", raw)
	}
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", fmt.Errorf("不能包含 ..: %s", raw)
	}
	if isDir {
		cleaned += "/"
	}
	return cleaned, nil
}

// syncExcluded 报告仓库相对路径 rel 是否命中导出边界排除表：末尾带 / 的条目
// 按目录前缀匹配（含目录自身，边界精确不误伤同前缀目录），其余条目整路径匹配。
func syncExcluded(rel string, excludes []string) bool {
	rel = strings.TrimPrefix(strings.ReplaceAll(rel, `\`, "/"), "./")
	for _, e := range excludes {
		if e == "" {
			continue
		}
		if strings.HasSuffix(e, "/") {
			dir := strings.TrimSuffix(e, "/")
			if rel == dir || strings.HasPrefix(rel, dir+"/") {
				return true
			}
			continue
		}
		if rel == e {
			return true
		}
	}
	return false
}

// normalizeAcceptedPath 校验并归一化 accepted_hits 的 path：必须是开源仓内
// 文件相对路径，不得是绝对路径/盘符或含 ..；统一为斜杠形态并 Clean。
func normalizeAcceptedPath(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", errors.New("不能为空")
	}
	if isAbsOrDrivePath(s) {
		return "", fmt.Errorf("必须是开源仓内相对路径（不能绝对路径或盘符）: %s", raw)
	}
	slashed := strings.ReplaceAll(s, `\`, "/")
	for _, seg := range strings.Split(slashed, "/") {
		if seg == ".." {
			return "", fmt.Errorf("不能包含 ..: %s", raw)
		}
	}
	cleaned := path.Clean(slashed)
	if cleaned == "." {
		return "", fmt.Errorf("不能指向仓库根本身: %s", raw)
	}
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", fmt.Errorf("不能包含 ..: %s", raw)
	}
	return cleaned, nil
}

// validateRepo 确认 open_repo 是存在的目录且为 git 仓库根目录（不是子目录，
// 也不是非仓库目录；git 不可用或不是仓库一律报错 fail-closed）。
func validateRepo(ctx context.Context, cfg *Config) error {
	info, err := os.Stat(cfg.OpenRepo)
	if err != nil {
		return fmt.Errorf("open_repo 不可用 %s: %w", cfg.OpenRepo, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("open_repo 不是目录: %s", cfg.OpenRepo)
	}
	g := NewGit(cfg.OpenRepo)
	top, err := g.TopLevel(ctx)
	if err != nil {
		return fmt.Errorf("open_repo 不是 git 仓库 %s: %w", cfg.OpenRepo, err)
	}
	topInfo, err := os.Stat(top)
	if err != nil {
		return fmt.Errorf("检查 git 顶层目录 %s: %w", top, err)
	}
	if !os.SameFile(info, topInfo) {
		return fmt.Errorf("open_repo 不是 git 仓库根目录: %s（顶层=%s）", cfg.OpenRepo, top)
	}
	return nil
}
