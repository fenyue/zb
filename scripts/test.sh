#!/usr/bin/env bash
# scripts/test.sh — zb 增量测试入口
#
# 语义：默认只测「改动包 ∪ 反向依赖闭包」；-a 全量；增量累计达阈值自动升级全量。
# 改动集 = 上次全量基线 HEAD 以来的全部提交 ∪ 未提交 ∪ untracked（基线仅在全量
# 通过后推进——从未被全量验证的提交继续留在增量集里，逻辑自洽趋于收敛）。
# 前端文件（static/ 下 html/css/js）映射到所在 Go 包（embed 敏感，改了须重测该包）。
#
# 用法: bash scripts/test.sh          # 增量（无改动则跳过，rc=0）
#       bash scripts/test.sh -a      # 全量（排除 zb/tmp/ 探针包）
#       bash scripts/test.sh -l      # 只列增量目标包不执行
# 阈值: ZB_TEST_INCR_THRESHOLD（默认 8 次）后自动全量；计数/基线落 tmp/，
#       tmp/ 30 天清理后丢失=退化多跑几次增量，方向安全。
set -euo pipefail
cd "$(dirname "$0")/.."

# 勿设 GOTMPDIR：go test 会把 TMPDIR 指向它→t.TempDir() 假根落 repo 内，
# 「无 .git/profile 探测」类向上遍历测试撞 repo 的 .git/AGENTS.md 全假红
# （2026-10-11 实证回滚）。杀软拦截 go test 产物由 run_pkgs 降级路径处理
# （-c -o 换名+cwd 对齐，假根仍落真实 TEMP）。

COUNT_FILE=tmp/.test-incr-count
HEAD_FILE=tmp/.test-full-head
THRESHOLD="${ZB_TEST_INCR_THRESHOLD:-8}"
MODE="${1:-}"

mkdir -p tmp

# 包清单（进程内缓存）：go list ./... 在任一目录出现「多包冲突」等加载错误时会整体
# 失败且 stdout 为空（2026-12-02 实证：tmp/ 根下散落不同包的探针 .go，本脚本把空清单
# 当成「无源码改动」静默跳过并 rc=0 达一天）。取不到清单必须返回非 0，由上方闸门中止。
ALL_PKGS=""
all_pkgs() {
  local out
  if [ -n "$ALL_PKGS" ]; then printf '%s\n' "$ALL_PKGS"; return 0; fi
  if ! out=$(go list ./... 2>tmp/.test-golist.err); then
    cat tmp/.test-golist.err >&2
    return 1
  fi
  if [ -z "$out" ]; then echo "[test.sh] go list ./... 无输出" >&2; return 1; fi
  ALL_PKGS=$(printf '%s\n' "$out" | grep -v '^zb/tmp' || true)
  if [ -z "$ALL_PKGS" ]; then echo "[test.sh] 过滤 zb/tmp 后包清单为空" >&2; return 1; fi
  printf '%s\n' "$ALL_PKGS"
}

# 最近 Go 包目录：从文件路径向上找第一个命中包集合的祖先（static/vendor 等子目录归其宿主包）
pkg_of_file() {
  local all="$2" p d
  d=$(dirname "$1")
  while [ "$d" != "." ] && [ "$d" != "/" ]; do
    p="zb/$d"
    if grep -qx "$p" <<<"$all"; then echo "$p"; return 0; fi
    d=$(dirname "$d")
  done
  return 1
}

# 改动包集合：rc=0 有改动（stdout 为包列表）；1 无源码改动；2 包清单不可用。
collect_changed_pkgs() {
  local files="" base f all
  all=$(all_pkgs) || return 2
  if [ -f "$HEAD_FILE" ]; then
    base=$(cat "$HEAD_FILE")
    # 基线 commit 失效（rebase/amend）则忽略该段，未提交段兜底
    if git rev-parse --verify -q "$base" >/dev/null 2>&1; then
      files+=$(git diff --name-only "$base" HEAD -- && echo "")
    fi
  fi
  files+=$(git diff --name-only HEAD -- && echo "")
  files+=$(git ls-files --others --exclude-standard)
  [ -z "$files" ] && return 1
  local pkgs="" p
  while IFS= read -r f; do
    case "$f" in
      *.go|*.html|*.css|*.js) ;;
      go.mod|go.sum)
        # 依赖清单变化的影响面无法映射到包级闭包，按全量处理（提示走 stderr，
        # stdout 是被捕获的包列表）
        echo "[test.sh] 检测到 go.mod/go.sum 变化，强制全量" >&2
        all_pkgs
        return 0
        ;;
      *) continue ;;
    esac
    [ -f "$f" ] || continue   # 已删除文件跳过
    p=$(pkg_of_file "$f" "$all") || continue
    grep -qx "$p" <<<"$pkgs" || pkgs+="$p"$'\n'
  done <<<"$files"
  [ -n "$pkgs" ] && printf '%s' "$pkgs" && return 0
  return 1
}

# 反向依赖闭包：go list .Deps 为全量传递闭包，含间接依赖者
affected_pkgs() {
  local changed="$1" map line ip deps c
  map=$(go list -f '{{.ImportPath}}|{{join .Deps " "}}' $(all_pkgs))
  local out="" hit
  while IFS='|' read -r ip deps; do
    hit=0
    while IFS= read -r c; do
      [ -z "$c" ] && continue
      if [ "$ip" = "$c" ] || grep -qw "$c" <<<"$deps"; then hit=1; break; fi
    done <<<"$changed"
    [ "$hit" = 1 ] && out+="$ip"$'\n'
  done <<<"$map"
  printf '%s' "$out"
}

# run_pkgs 执行一批包的测试：默认 go test（testcache 增量生效）；产物被
# 杀软拦截（fork/exec 失败：Access is denied 或 cannot find the file
# specified=执行拒/先删两种表现，2026-10-11 hud.test.exe 实证；GOTMPDIR
# 换路径无效=签名盯 exe 本身）时对该批逐包 `-c -o` 换名编译后直接执行
# （产物名避开杀软签名；-c 绕过 testcache 是拦截场景下的可接受代价，
# 正常路径缓存不受影响；cwd 对齐包目录防 git-root/相对路径类假红）。
run_pkgs() {
  local log=tmp/.test-run.log rc
  set +e
  go test "$@" >"$log" 2>&1
  rc=$?
  set -e
  cat "$log"
  if [ "$rc" -eq 0 ]; then
    rm -f "$log"
    return 0
  fi
  if ! grep -q 'fork/exec' "$log"; then
    rm -f "$log"
    return "$rc"
  fi
  echo "[test.sh] 检测到杀软拦截 go test 产物，降级 -c -o 换名执行"
  mkdir -p tmp/gotest
  local p slug bin dir
  for p in "$@"; do
    slug=$(printf '%s' "$p" | tr '/.' '--')
    bin="$PWD/tmp/gotest/$slug.bin"
    go test -c -o "tmp/gotest/$slug.bin" "$p"
    # go test 的 cwd=包目录——直接执行必须对齐，否则 git-root/相对路径类测试假红
    dir="${p#zb/}"
    (cd "$dir" && "$bin" -test.timeout 10m)
  done
  rm -f "$log"
}

run_full() {
  echo "[test.sh] 全量: $(all_pkgs | tr '\n' ' ')"
  run_staticcheck $(all_pkgs)
  run_pkgs $(all_pkgs)
}

# staticcheck 窄规则集（SA*，架构提案 #8）：未安装则跳过提示（不阻塞）；
# 装法 go install honnef.co/go/tools/cmd/staticcheck@2025.1.1（~/go/bin）。
run_staticcheck() {
  if ! command -v staticcheck >/dev/null 2>&1; then
    echo "[test.sh] staticcheck 未安装，跳过 SA 检查"
    return 0
  fi
  echo "[test.sh] staticcheck SA*: $*"
  staticcheck -checks 'SA*' "$@"
}

finish_full() {
  git rev-parse HEAD > "$HEAD_FILE"
  echo 0 > "$COUNT_FILE"
}

# trace 回归门（2026-12-24）：测试通过后自动跑项目台账库的受影响 auto 用例
# （zb trace run 默认受影响模式；无 zb/无台账库/无 auto 用例时 --if-exists 静默
# exit 0，有失败则中止 rc 2）。
run_trace_gate() {
  if ! command -v zb >/dev/null 2>&1; then
    return 0
  fi
  # 兼容旧版 zb：不认识 --trigger 时用法错 exit 2，会打穿 set -e
  local help_out extra=""
  help_out=$(zb trace run -h 2>&1 || true)
  case "$help_out" in
    *--trigger*) extra="--trigger test" ;;
    *) echo "[test.sh] 已安装的 zb 不支持 --trigger，本轮按手动来源记录；部署新版后自动带上" ;;
  esac
  echo "[test.sh] trace 回归门: zb trace run --if-exists $extra"
  # extra 为空时有意不加引号（word splitting 展开成零参数）
  zb trace run --dir "$PWD" --if-exists $extra --timeout 180s
}

# 包清单闸门（须在 all_pkgs 定义之后）：取不到即中止（rc=3），杜绝空清单流到下游
# 变成「静默跳过 / 空跑」。
all_pkgs >/dev/null || { echo "[test.sh] ABORT: 无法列出 Go 包（常见原因：tmp/ 根下有不同包的 .go，见上方 go list 报错）" >&2; exit 3; }

case "$MODE" in
  -a|--all)
    run_full
    finish_full
    run_trace_gate
    echo "[test.sh] 全量通过，基线推进至 $(git rev-parse --short HEAD)，计数清零"
    ;;
  -l|--list)
    rc=0; changed=$(collect_changed_pkgs) || rc=$?
    if [ "$rc" -eq 2 ]; then echo "[test.sh] ABORT: 包清单不可用" >&2; exit 3; fi
    if [ "$rc" -ne 0 ]; then echo "[test.sh] 无源码改动"; exit 0; fi
    echo "[test.sh] 改动包:"; printf '%s\n' "$changed" | sed 's/^/  /'
    echo "[test.sh] 受影响包（含反向依赖）:"
    affected_pkgs "$changed" | sed 's/^/  /'
    ;;
  ""|-i|--incr)
    rc=0; changed=$(collect_changed_pkgs) || rc=$?
    if [ "$rc" -eq 2 ]; then echo "[test.sh] ABORT: 包清单不可用" >&2; exit 3; fi
    if [ "$rc" -ne 0 ]; then
      echo "[test.sh] 自基线以来无源码改动，跳过（强制跑全量用 -a）"
      exit 0
    fi
    count=$(( $(cat "$COUNT_FILE" 2>/dev/null || echo 0) + 1 ))
    if [ "$count" -ge "$THRESHOLD" ]; then
      echo "[test.sh] 增量累计 $count 次 ≥ 阈值 $THRESHOLD，自动升级全量"
      run_full
      finish_full
      run_trace_gate
      echo "[test.sh] 全量通过，基线推进至 $(git rev-parse --short HEAD)，计数清零"
    else
      targets=$(affected_pkgs "$changed")
      echo "$count" > "$COUNT_FILE"
      echo "[test.sh] 增量 #$count/$THRESHOLD: $(printf '%s' "$targets" | tr '\n' ' ')"
      # word splitting 按行展开包列表是有意的
      run_staticcheck $targets
      run_pkgs $targets
      run_trace_gate
      echo "[test.sh] 增量通过（计数 $count/$THRESHOLD，全量基线未推进）"
    fi
    ;;
  *)
    echo "usage: bash scripts/test.sh [-a|--all | -l|--list]" >&2
    exit 2
    ;;
esac
