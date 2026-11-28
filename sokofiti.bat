@echo off
setlocal EnableExtensions
cd /d "%~dp0"
title SokoFiti

rem  sokofiti.bat [start|stop|otp|status|logs|reset]      (no argument = start)
rem  Needs only Docker Desktop. Installs cloudflared with winget if it is missing.

set "ACTION=%~1"
if "%ACTION%"=="" set "ACTION=start"
if /i "%ACTION%"=="start"  goto :start
if /i "%ACTION%"=="stop"   goto :stop
if /i "%ACTION%"=="otp"    goto :otp
if /i "%ACTION%"=="status" goto :status
if /i "%ACTION%"=="logs"   goto :logs
if /i "%ACTION%"=="reset"  goto :reset
echo Usage: sokofiti.bat [start^|stop^|otp^|status^|logs^|reset]
exit /b 1

:start
echo.
echo === SokoFiti live test: start ===
call :need_docker
if errorlevel 1 goto :fail

where cloudflared >nul 2>&1
if errorlevel 1 (
  echo cloudflared is not installed. Installing it with winget...
  winget install --id Cloudflare.cloudflared -e --accept-package-agreements --accept-source-agreements
  echo.
  echo cloudflared is installed. Close this window and run sokofiti.bat again so Windows picks it up.
  pause
  exit /b 0
)

if not exist .env (
  call :init_env
  if errorlevel 1 goto :fail
)

echo.
echo [1/3] Starting the stack. The first build takes several minutes...
docker compose up -d --build --wait
if errorlevel 1 (
  echo.
  echo The stack did not come up healthy. See: docker compose ps   and   docker compose logs
  goto :fail
)

echo.
echo Waiting for the API on port 8082...
set "UP="
for /l %%i in (1,1,30) do (
  if not defined UP (
    curl.exe -fsS http://localhost:8082/healthz >nul 2>&1 && set "UP=1"
    if not defined UP timeout /t 2 /nobreak >nul
  )
)
if not defined UP (
  echo The API did not answer on port 8082. See: docker compose logs api
  goto :fail
)

echo.
echo [2/3] Opening the public https tunnel...
taskkill /im cloudflared.exe /f >nul 2>&1
del tunnel.log tunnel-url.txt >nul 2>&1
start "SokoFiti tunnel (leave open)" /min cmd /c "cloudflared tunnel --url http://localhost:8082 > tunnel.log 2>&1"
set "URL="
for /l %%i in (1,1,30) do (
  if not defined URL (
    for /f "usebackq delims=" %%U in (`powershell -NoProfile -ExecutionPolicy Bypass -File scripts\get-tunnel-url.ps1 tunnel.log`) do set "URL=%%U"
    if not defined URL timeout /t 2 /nobreak >nul
  )
)
if not defined URL (
  echo No tunnel address appeared. Look inside tunnel.log for the reason.
  goto :fail
)
>tunnel-url.txt echo %URL%
echo %URL%| clip

echo.
echo [3/3] Checking the public address...
set "PUBLIC="
for /l %%i in (1,1,15) do (
  if not defined PUBLIC (
    curl.exe -fsS %URL%/healthz >nul 2>&1 && set "PUBLIC=1"
    if not defined PUBLIC timeout /t 2 /nobreak >nul
  )
)
if not defined PUBLIC echo The address exists but is not answering yet. Give it a minute, then try again.

echo.
echo ============================================================
echo   SokoFiti is live for testing
echo   API address (copied to your clipboard):
echo   %URL%
echo.
echo   Use it as baseUrl in the app. It changes every time you start.
echo ============================================================
goto :menu

:menu
echo.
echo   [O] Show sign-up codes (SMS is off in dev)
echo   [L] Show the latest API log lines
echo   [S] Stop everything and exit
echo   [Q] Quit this window and leave SokoFiti running
choice /c OLSQ /n /m "Choose: "
if errorlevel 4 exit /b 0
if errorlevel 3 goto :stop_menu
if errorlevel 2 (
  docker compose logs api --tail 40
  goto :menu
)
call :otp
goto :menu

:stop_menu
call :stop
pause
exit /b 0

:stop
echo Stopping the tunnel and the stack...
taskkill /im cloudflared.exe /f >nul 2>&1
docker compose down
echo Stopped. Your data is kept; use "sokofiti.bat reset" to wipe it.
exit /b 0

:otp
echo Latest sign-up codes from the last 5 minutes:
docker compose logs api --since 5m 2>&1 | findstr /c:"Your SokoFiti code"
exit /b 0

:status
docker compose ps
echo.
if exist tunnel-url.txt (
  set /p CURRENT=<tunnel-url.txt
  call echo Tunnel address: %%CURRENT%%
) else (
  echo No tunnel address recorded.
)
exit /b 0

:logs
docker compose logs -f --tail 50 api
exit /b 0

:reset
echo This deletes ALL local test data (users, listings, images).
set "SURE="
set /p "SURE=Type YES to continue: "
if /i not "%SURE%"=="YES" (
  echo Cancelled.
  exit /b 0
)
taskkill /im cloudflared.exe /f >nul 2>&1
docker compose down -v
echo Wiped.
exit /b 0

:need_docker
docker info >nul 2>&1
if not errorlevel 1 exit /b 0
echo Docker is not running. Trying to start Docker Desktop...
if exist "%ProgramFiles%\Docker\Docker\Docker Desktop.exe" start "" "%ProgramFiles%\Docker\Docker\Docker Desktop.exe"
for /l %%i in (1,1,40) do (
  docker info >nul 2>&1 && exit /b 0
  timeout /t 3 /nobreak >nul
)
echo Docker did not start. Install Docker Desktop, start it, then run this again.
exit /b 1

:init_env
echo First run: generating signing keys and secrets into .env ...
docker run --rm -e CGO_ENABLED=0 -v "%CD%\backend:/src" -w /src golang:1.22-alpine go run ./cmd/sokotool keygen > .env 2> init.err
if errorlevel 1 (
  type init.err
  del .env >nul 2>&1
  exit /b 1
)
powershell -NoProfile -ExecutionPolicy Bypass -File scripts\init-env.ps1
if errorlevel 1 (
  del .env >nul 2>&1
  exit /b 1
)
del init.err >nul 2>&1
exit /b 0

:fail
echo.
echo Something failed. Scroll up for the reason.
pause
exit /b 1
