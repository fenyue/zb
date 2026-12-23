@echo off
rem One-shot init for a fresh machine after cloning/copying this repo:
rem check Go - deploy (build+install+doctor) - print first-run guide.
rem Data root is created by install; existing db is never touched.
rem Pure ASCII + CRLF.
setlocal
cd /d "%~dp0.."

where go >nul 2>nul
if errorlevel 1 (
  echo INIT FAILED: Go toolchain not found in PATH. Install Go 1.26+ first.
  exit /b 1
)

call scripts\deploy.cmd
if errorlevel 1 goto :fail

rem Statusbar asar patch ensure (2026-11-27): ZCode auto-update strips the
rem asar patch (state=clean/needs_reinstall); check-driven install, UAC pops
rem only when actually missing. Uses dist\zb.exe - the exe deploy.cmd built.
set SB_STATE=
for /f "tokens=1,2 delims=:, " %%A in ('dist\zb.exe statusbar check 2^>nul') do if %%A=="state" set "SB_STATE=%%~B"
if "%SB_STATE%"=="injected" (
  echo statusbar: asar patch present - skip ^(no UAC^).
  goto :sb_done
)
if "%SB_STATE%"=="" (
  echo WARN: statusbar check no state line - ZCode desktop app.asar not found? Skipped.
  goto :sb_done
)
echo statusbar: asar patch missing/stale ^(state=%SB_STATE%^) - reinstalling, UAC prompt expected...
dist\zb.exe statusbar install
if errorlevel 1 (
  echo WARN: statusbar install failed - statusbar and the zb sidebar button stay
  echo WARN: hidden until re-run manually: dist\zb.exe statusbar install
)
:sb_done

rem keep-warm asar patch check (2026-12-02): second manual ZCode asar patch,
rem session keep-warm 30s to 10min, see scripts/zcode-keepwarm-patch.py.
rem Detect-only: apply/revert need an elevated terminal, so this never
rem auto-elevates and never fails the deploy. A ZCode auto-update strips
rem this patch the same way it strips the statusbar one above.
where python >nul 2>nul
if errorlevel 1 (
  echo WARN: python not found - keep-warm patch check skipped.
  goto :kw_done
)
rem call is mandatory: python may resolve to pyenv's python.bat shim, and a .bat
rem invoked from a batch file without call never returns control.
call python "%~dp0zcode-keepwarm-patch.py" --check
if not errorlevel 1 goto :kw_done
if errorlevel 2 (
  echo WARN: keep-warm check could not read or recognize app.asar - ZCode version changed?
  echo WARN: see the script header, re-locate the constants first.
  goto :kw_done
)
echo WARN: keep-warm patch not active - reopening a session pays the cold start again.
echo WARN: to apply, run in an elevated terminal:
echo WARN:   python "%~dp0zcode-keepwarm-patch.py" --apply
:kw_done

rem permission-timeout engine patch check (2026-12-23): default permissionTimeoutMs
rem 60000ms (1min) in zcode.cjs; detect-only, never fails the deploy.
where python >nul 2>nul
if errorlevel 1 (
  echo WARN: python not found - permission-timeout patch check skipped.
  goto :pt_done
)
call python "%~dp0zcode-permission-timeout-patch.py" --check
if not errorlevel 1 goto :pt_done
if errorlevel 2 (
  echo WARN: permission-timeout check could not recognize zcode.cjs - ZCode version changed?
  goto :pt_done
)
echo WARN: permission-timeout patch not active - permission approvals have NO timeout.
echo WARN: run to apply (UAC prompt expected on Windows):
echo WARN:   python "%~dp0zcode-permission-timeout-patch.py" --apply
:pt_done

echo.
echo === First-run guide ===
echo 1. Restart ZCode so hook/MCP registration takes effect.
echo 2. Fresh machine with empty db: import lessons/knowledge or run
echo    dist\zb.exe sync-pull to sync from the other machine, see docs\SETUP.md.
echo 3. Data root: first existing drive D..Z as <drive>\.zcode_data, else HOME.
goto :eof

:fail
echo INIT FAILED.
exit /b 1
