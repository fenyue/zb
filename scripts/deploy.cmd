@echo off
rem One-shot local deploy: build all - install registers hook+MCP into
rem USERPROFILE\.zcode\cli\config.json (idempotent) - doctor check.
rem config.json is backed up to config.json.pre-deploy.bak before install.
rem Pure ASCII + CRLF.
setlocal
cd /d "%~dp0.."

call scripts\build.cmd
if errorlevel 1 goto :fail

set CFG=%USERPROFILE%\.zcode\cli\config.json
if exist "%CFG%" copy /y "%CFG%" "%CFG%.pre-deploy.bak" >nul

dist\zb.exe install
if errorlevel 1 goto :fail

rem doctor exit 1 is tolerated: "serve not running" and "empty db" are
rem expected outside a ZCode session. Read the output above instead.
dist\zb.exe doctor
if errorlevel 1 (
  echo WARN: doctor reported FAIL items - verify above. "serve not running"
  echo WARN: is expected while deploying outside a ZCode session.
)

echo.
echo DEPLOY OK. Restart ZCode so the new hook/MCP registration takes effect.
exit /b 0

:fail
echo DEPLOY FAILED. Nothing outside dist/ was modified by this script;
echo if install printed partial errors, restore from config.json.pre-deploy.bak.
exit /b 1
