@echo off
rem Build zb for windows/amd64 plus darwin/arm64, darwin/amd64 and linux/amd64.
rem Usage: build.cmd [all|win] - deploy passes "win".
rem Pure ASCII + CRLF. Outputs land in dist\ (gitignored).
rem If your network needs a Go module proxy, set GOPROXY in your environment.
setlocal
cd /d "%~dp0.."

set CGO_ENABLED=0

if not exist dist mkdir dist

set TARGET=%1
if "%TARGET%"=="" set TARGET=all

rem Version injection: set ZB_VERSION=0.4.4 before running a release build.
rem Unset = binary reports the default in serve.go (still correct for deploys).
set LDFLAGS=-s -w
if not "%ZB_VERSION%"=="" set LDFLAGS=%LDFLAGS% -X zb/internal/serve.Version=%ZB_VERSION%
echo version: %ZB_VERSION%

set GOOS=windows
set GOARCH=amd64
go build -trimpath -ldflags "%LDFLAGS%" -o dist\zb.exe ./cmd/zb
if errorlevel 1 goto :fail
echo dist\zb.exe built

if /i "%TARGET%"=="win" goto :done

set GOOS=darwin
set GOARCH=arm64
go build -trimpath -ldflags "%LDFLAGS%" -o dist\zb-darwin-arm64 ./cmd/zb
if errorlevel 1 goto :fail

set GOOS=darwin
set GOARCH=amd64
go build -trimpath -ldflags "%LDFLAGS%" -o dist\zb-darwin-amd64 ./cmd/zb
if errorlevel 1 goto :fail

set GOOS=linux
set GOARCH=amd64
go build -trimpath -ldflags "%LDFLAGS%" -o dist\zb-linux-amd64 ./cmd/zb
if errorlevel 1 goto :fail

:done
for %%F in (dist\zb.exe dist\zb-darwin-arm64 dist\zb-darwin-amd64 dist\zb-linux-amd64) do if exist %%F echo %%F %%~zF bytes
echo BUILD OK (%TARGET%)
exit /b 0

:fail
echo BUILD FAILED
exit /b 1
