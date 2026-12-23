#!/usr/bin/env python3
"""ZCode 权限审批超时补丁：引擎 permissionTimeoutMs 缺省 60000ms（1 分钟）。

背景（2026-12-23）：ZCode 桌面引擎只在会话配置显式给出 permissionTimeoutMs 时才给
权限请求设超时；缺省时权限审批（含 zb 围栏 PreToolUse ask）会无限等待。引擎已有
requestClient timeout -> 权限服务 catch -> permission.resolved deny -> 工具拒绝 ->
模型继续的完整链路，本补丁只在会话运行时构造处补上 1 分钟默认值。保留显式
e.config.permissionTimeoutMs 优先；可用环境变量 ZCODE_PERMISSION_TIMEOUT_MS 覆盖
缺省（仅用于探针/调参）。只影响新启动的会话进程，不重启已在运行的 ZCode。

用法:
  python scripts/zcode-permission-timeout-patch.py --check    [--path P] [--backup-dir D]
  python scripts/zcode-permission-timeout-patch.py --apply    [--path P] [--backup-dir D] [--ms 60000]
  python scripts/zcode-permission-timeout-patch.py --revert   [--path P] [--backup-dir D]
  python scripts/zcode-permission-timeout-patch.py --selftest

退出码:
  --check : 0=已打补丁  1=未打（需 apply）  2=锚点/状态非预期（ZCode 版本已变或文件被改）
            3=文件不可读
  --apply : 0=成功（含已打跳过）  2=状态不符  3=无写权限/读失败  4=写后回读校验失败
  --revert: 0=成功（含未打跳过）  2=状态不符  3=无写权限/读失败  4=写后回读校验失败
  --selftest: 0=通过  2=失败

不变量:
  - 精确唯一锚点 `permissionTimeoutMs:e.config.permissionTimeoutMs,sessionId:e.sessionId`
    全文件恰好 1 次才允许写入；未知状态一律拒绝写、不改原文件。
  - 写入走同目录临时文件 + fsync + os.replace 原子替换，保留权限位；备份为原始字节。
  - revert 以逆替换还原，结果必须与备份逐字节一致（备份缺失/不符则拒绝，不冒险覆盖）。
  - ZCode 自动更新会覆盖 zcode.cjs；升级后先 --check，未打再 --apply。
"""
import hashlib
import json
import os
import re
import stat
import subprocess
import sys
import tempfile
import time

ORIGINAL = b"permissionTimeoutMs:e.config.permissionTimeoutMs,sessionId:e.sessionId"
PATCHED_TMPL = (
    b"permissionTimeoutMs:e.config.permissionTimeoutMs??"
    b"(Number(process.env.ZCODE_PERMISSION_TIMEOUT_MS)||%d),sessionId:e.sessionId"
)
PATCHED_RE = re.compile(
    rb"permissionTimeoutMs:e\.config\.permissionTimeoutMs\?\?"
    rb"\(Number\(process\.env\.ZCODE_PERMISSION_TIMEOUT_MS\)\|\|(\d+)\),sessionId:e\.sessionId"
)
DEFAULT_MS = 60000
MAX_MS = 86400000
BACKUP_DIR_DEFAULT = os.path.join(os.path.expanduser("~"), ".zcode", "zb-backup", "zcode-permission-timeout")

EXIT_OK, EXIT_UNPATCHED, EXIT_STATE, EXIT_IO, EXIT_VERIFY = 0, 1, 2, 3, 4


def default_path():
    if sys.platform == "darwin":
        return "/Applications/ZCode.app/Contents/Resources/glm/zcode.cjs"
    if sys.platform.startswith("win"):
        return r"C:\Program Files\ZCode\resources\glm\zcode.cjs"
    return ""


LOG_LINES = []
RESULT_FILE = None
ELEVATED = False


def log(msg):
    line = time.strftime("%H:%M:%S ") + msg
    print(line, flush=True)
    LOG_LINES.append(line)


def inspect_state(data):
    """返回 (state, ms)。state ∈ unpatched / patched / unknown。"""
    orig = data.count(ORIGINAL)
    matches = list(PATCHED_RE.finditer(data))
    if orig == 1 and not matches:
        return "unpatched", None
    if orig == 0 and len(matches) == 1:
        return "patched", int(matches[0].group(1))
    return "unknown", None


def forward(data, ms):
    return data.replace(ORIGINAL, PATCHED_TMPL % ms, 1)


def backward(data):
    return PATCHED_RE.sub(ORIGINAL, data, count=1)


def write_backup(path, blob):
    os.makedirs(os.path.dirname(path), exist_ok=True)
    tmp = path + ".tmp"
    with open(tmp, "wb") as f:
        f.write(blob)
        f.flush()
        os.fsync(f.fileno())
    os.replace(tmp, path)


def writable(path):
    """实际打开 r+b 试探写权限（os.access 在 Windows Program Files 会误报 True）。"""
    try:
        with open(path, "r+b"):
            return True
    except OSError:
        return False


def build_cmd_ps(script, args):
    """构造 PowerShell Start-Process -Verb RunAs 命令行（单字符串传参保空格）。"""
    def q(s):
        return "'" + s.replace("'", "''") + "'"

    argline = " ".join('"%s"' % a.replace('"', '\\"') for a in args)
    exe = sys.executable
    if exe.lower().endswith("pythonw.exe"):
        cand = exe[:-10] + "python.exe"
        if os.path.exists(cand):
            exe = cand
    return "Start-Process -Verb RunAs -WindowStyle Hidden -FilePath %s -ArgumentList %s" % (q(exe), q(argline))


def elevate_and_wait(mode, path, backup_dir, ms):
    """Windows 无写权限时弹 UAC 重执行自身，读结果文件并转发输出。"""
    global RESULT_FILE, LOG_LINES
    script = os.path.abspath(__file__)
    rf = os.path.join(tempfile.gettempdir(), "zb-permtimeout-elevated-%d.json" % os.getpid())
    try:
        os.unlink(rf)
    except OSError:
        pass
    args = [script, mode, "--elevated", "--path", path, "--backup-dir", backup_dir,
            "--ms", str(ms), "--result-file", rf]
    ps = build_cmd_ps(script, args)
    try:
        subprocess.Popen(["powershell", "-NoProfile", "-Command", ps], close_fds=True)
    except OSError as e:
        log("ABORT: 启动提权 PowerShell 失败: %r" % (e,))
        return EXIT_IO
    print("UAC 提权弹窗待确认：请在弹窗中允许管理员权限（等待 45 秒）…", flush=True)
    deadline = time.time() + 45
    while time.time() < deadline:
        time.sleep(0.5)
        if not os.path.exists(rf):
            continue
        try:
            with open(rf, "r", encoding="utf-8") as f:
                env = json.load(f)
            break
        except (OSError, ValueError):
            continue
    else:
        log("ABORT: UAC 未确认或超时；未改文件。稍后重跑 --check 复核，或提权终端再 --apply")
        return EXIT_IO
    try:
        os.unlink(rf)
    except OSError:
        pass
    for line in env.get("log", []):
        print(line, flush=True)
    return int(env.get("rc", EXIT_IO))


def atomic_write(path, blob):
    st = os.stat(path)
    d = os.path.dirname(path) or "."
    tmp = os.path.join(d, ".zb-permtimeout-%d.tmp" % os.getpid())
    try:
        with open(tmp, "xb") as f:
            f.write(blob)
            f.flush()
            os.fsync(f.fileno())
        try:
            os.chmod(tmp, stat.S_IMODE(st.st_mode))
        except OSError:
            pass
        os.replace(tmp, path)
    except BaseException:
        try:
            os.unlink(tmp)
        except OSError:
            pass
        raise


def run_file(mode, path, backup_dir, ms):
    """对真实文件执行 check/apply/revert，返回退出码。"""
    try:
        with open(path, "rb") as f:
            data = f.read()
    except OSError as e:
        log("ABORT: 文件不可读: %r" % (e,))
        return EXIT_IO
    state, cur_ms = inspect_state(data)
    log("path=%s sha=%s state=%s%s"
        % (path, hashlib.sha256(data).hexdigest()[:16], state,
           "" if cur_ms is None else " ms=%d" % cur_ms))
    if state == "unknown":
        log("ABORT: 锚点非预期（原始锚点或补丁形态必须恰好 1 次）——ZCode 版本已变，拒绝写入")
        return EXIT_STATE
    if mode == "--check":
        if state == "patched":
            return EXIT_OK
        return EXIT_UNPATCHED
    needs_change = ((mode == "--apply" and (state == "unpatched" or cur_ms != ms))
                    or (mode == "--revert" and state == "patched"))
    if needs_change and not writable(path):
        if ELEVATED:
            log("ABORT: 提权子进程仍无写权限")
            return EXIT_IO
        if sys.platform.startswith("win"):
            return elevate_and_wait(mode, path, backup_dir, ms)
        if sys.platform == "darwin":
            log("ABORT: 无写权限（macOS App Management TCC 拦截）：请在本机终端运行本脚本并点允许，"
                "ssh 远程会话无法授权")
            return EXIT_IO
        log("ABORT: 无写权限")
        return EXIT_IO

    bak = os.path.join(backup_dir, "zcode.cjs.orig")
    if mode == "--apply":
        if state == "patched" and cur_ms == ms:
            log("already patched - no write")
            return EXIT_OK
        if state == "patched":
            # 已打补丁但默认毫秒数不同：只改数字，备份保持原始字节。
            orig = backward(data)
            if os.path.exists(bak):
                with open(bak, "rb") as f:
                    if f.read() != orig:
                        log("ABORT: 现有备份与逆替换原始态不一致，拒绝更新: %s" % bak)
                        return EXIT_STATE
            else:
                try:
                    write_backup(bak, orig)
                except OSError as e:
                    log("ABORT: 备份写入失败: %r" % (e,))
                    return EXIT_IO
                log("backup -> %s (%d bytes)" % (bak, len(orig)))
            target = PATCHED_RE.sub(PATCHED_TMPL % ms, data, count=1)
            if inspect_state(target) != ("patched", ms):
                log("ABORT: 更新默认毫秒数自检失败，拒绝写入")
                return EXIT_STATE
            log("update default ms: %d -> %d" % (cur_ms, ms))
        else:
            target = forward(data, ms)
            if inspect_state(target) != ("patched", ms):
                log("ABORT: 补丁结果自检失败，拒绝写入")
                return EXIT_STATE
            try:
                write_backup(bak, data)
            except OSError as e:
                log("ABORT: 备份写入失败: %r" % (e,))
                return EXIT_IO
            log("backup -> %s (%d bytes)" % (bak, len(data)))
    else:
        if state == "unpatched":
            log("already original - no write")
            return EXIT_OK
        target = backward(data)
        if inspect_state(target) != ("unpatched", None):
            log("ABORT: 逆替换结果自检失败，拒绝写入")
            return EXIT_STATE
        if not os.path.exists(bak):
            log("ABORT: 备份不存在，无法证明逐字节还原，拒绝 revert: %s" % bak)
            return EXIT_STATE
        with open(bak, "rb") as f:
            if f.read() != target:
                log("ABORT: 备份与逆替换结果不一致（可能 ZCode 已升级），拒绝覆盖: %s" % bak)
                return EXIT_STATE

    try:
        atomic_write(path, target)
    except OSError as e:
        log("ABORT: 写入失败（Windows 需管理员终端）: %r" % (e,))
        return EXIT_IO
    try:
        with open(path, "rb") as f:
            check = f.read()
    except OSError as e:
        log("ABORT: 写后回读失败: %r" % (e,))
        return EXIT_VERIFY
    ok = check == target
    log("verify=%s sha=%s size=%d" % ("OK" if ok else "FAIL", hashlib.sha256(check).hexdigest(), len(check)))
    return EXIT_OK if ok else EXIT_VERIFY


def selftest():
    """离线夹具：状态机、幂等、未知状态拒写、还原逐字节一致、重复锚点拒绝。"""
    orig_blob = b"prefix;" + ORIGINAL + b";suffix"
    with tempfile.TemporaryDirectory(prefix="zb-permtimeout-test-") as td:
        path = os.path.join(td, "zcode.cjs")
        bakdir = os.path.join(td, "bak")
        with open(path, "wb") as f:
            f.write(orig_blob)
        cases = []
        cases.append(("unpatched check=1", run_file("--check", path, bakdir, DEFAULT_MS) == EXIT_UNPATCHED))
        cases.append(("apply ok", run_file("--apply", path, bakdir, DEFAULT_MS) == EXIT_OK))
        with open(path, "rb") as f:
            patched_blob = f.read()
        cases.append(("patched blob differs", patched_blob != orig_blob))
        cases.append(("patched check=0", run_file("--check", path, bakdir, DEFAULT_MS) == EXIT_OK))
        cases.append(("idempotent apply", run_file("--apply", path, bakdir, DEFAULT_MS) == EXIT_OK))
        with open(path, "rb") as f:
            cases.append(("idempotent bytes", f.read() == patched_blob))
        cases.append(("apply new ms", run_file("--apply", path, bakdir, 1500) == EXIT_OK))
        with open(path, "rb") as f:
            changed = f.read()
        cases.append(("new ms stored", inspect_state(changed) == ("patched", 1500)))
        with open(os.path.join(bakdir, "zcode.cjs.orig"), "rb") as f:
            cases.append(("backup still original", f.read() == orig_blob))
        cases.append(("restore default ms", run_file("--apply", path, bakdir, DEFAULT_MS) == EXIT_OK))
        with open(path, "rb") as f:
            cases.append(("restored patched bytes", f.read() == patched_blob))
        cases.append(("revert ok", run_file("--revert", path, bakdir, DEFAULT_MS) == EXIT_OK))
        with open(path, "rb") as f:
            cases.append(("revert exact", f.read() == orig_blob))
        cases.append(("revert idempotent", run_file("--revert", path, bakdir, DEFAULT_MS) == EXIT_OK))

        # 重复锚点：必须 unknown 且 apply 不改文件
        dup = b"a" + ORIGINAL + b"b" + ORIGINAL
        with open(path, "wb") as f:
            f.write(dup)
        cases.append(("dup check=2", run_file("--check", path, bakdir, DEFAULT_MS) == EXIT_STATE))
        cases.append(("dup apply=2", run_file("--apply", path, bakdir, DEFAULT_MS) == EXIT_STATE))
        with open(path, "rb") as f:
            cases.append(("dup untouched", f.read() == dup))

        # 升级覆盖后的混合态：original + patched 同时存在 -> unknown
        mixed = ORIGINAL + patched_blob
        with open(path, "wb") as f:
            f.write(mixed)
        cases.append(("mixed check=2", run_file("--check", path, bakdir, DEFAULT_MS) == EXIT_STATE))

        # 备份不符时 revert 拒写
        if os.path.exists(os.path.join(bakdir, "zcode.cjs.orig")):
            os.replace(os.path.join(bakdir, "zcode.cjs.orig"), os.path.join(td, "old.bak"))
        with open(path, "wb") as f:
            f.write(patched_blob)
        with open(os.path.join(bakdir, "zcode.cjs.orig"), "wb") as f:
            f.write(b"different backup")
        cases.append(("revert stale backup=2", run_file("--revert", path, bakdir, DEFAULT_MS) == EXIT_STATE))
        with open(path, "rb") as f:
            cases.append(("revert stale untouched", f.read() == patched_blob))

        # 显式 ms 应用与解析
        with open(path, "wb") as f:
            f.write(orig_blob)
        cases.append(("custom ms apply", run_file("--apply", path, bakdir, 1500) == EXIT_OK))
        st, ms = inspect_state(open(path, "rb").read())
        cases.append(("custom ms parsed", st == "patched" and ms == 1500))
        cases.append(("custom ms check=0", run_file("--check", path, bakdir, DEFAULT_MS) == EXIT_OK))

    failed = [name for name, ok in cases if not ok]
    for name, ok in cases:
        print(("PASS " if ok else "FAIL ") + name)
    if failed:
        log("SELFTEST FAIL: %s" % ", ".join(failed))
        return EXIT_STATE
    log("SELFTEST PASS (%d cases)" % len(cases))
    return EXIT_OK


def main():
    global RESULT_FILE, ELEVATED
    try:
        sys.stdout.reconfigure(errors="replace")
    except AttributeError:
        pass
    args = sys.argv[1:]
    ELEVATED = "--elevated" in args
    path, backup_dir, ms = default_path(), BACKUP_DIR_DEFAULT, DEFAULT_MS
    for i, a in enumerate(args):
        if i + 1 >= len(args):
            break
        if a == "--path":
            path = args[i + 1]
        elif a == "--backup-dir":
            backup_dir = args[i + 1]
        elif a == "--result-file":
            RESULT_FILE = args[i + 1]
        elif a == "--ms":
            try:
                ms = int(args[i + 1])
            except ValueError:
                log("ABORT: --ms 必须是正整数")
                return EXIT_STATE
    rc = 0
    modes = [a for a in args if a in ("--check", "--apply", "--revert", "--selftest")]
    if len(modes) != 1:
        print(__doc__)
        rc = EXIT_STATE
    elif modes[0] == "--selftest":
        rc = selftest()
    elif not path:
        log("ABORT: 当前平台无默认 zcode.cjs 路径，请用 --path 指定")
        rc = EXIT_IO
    elif ms <= 0 or ms > MAX_MS:
        log("ABORT: --ms 超出范围 (1..%d): %d" % (MAX_MS, ms))
        rc = EXIT_STATE
    else:
        rc = run_file(modes[0], path, backup_dir, ms)
    if RESULT_FILE:
        try:
            with open(RESULT_FILE, "w", encoding="utf-8") as f:
                json.dump({"rc": rc, "log": LOG_LINES}, f)
        except OSError:
            pass
    return rc


if __name__ == "__main__":
    sys.exit(main())
