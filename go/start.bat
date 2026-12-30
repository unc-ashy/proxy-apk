@echo off
setlocal EnableExtensions
title Ace Proxy
cd /d "%~dp0"

rem ---------------------------------------------------------------
rem  Ace Proxy launcher: builds and runs the proxy + the website on
rem  this PC, and opens it up so friends OUTSIDE your Wi-Fi can join.
rem ---------------------------------------------------------------

rem 1) Administrator rights (needed once so Windows Firewall lets friends in)
if /i not "%~1"=="elevated" (
  net session >nul 2>&1
  if errorlevel 1 (
    echo Asking for administrator rights to open the Windows Firewall...
    powershell -NoProfile -Command "Start-Process -FilePath '%~f0' -ArgumentList 'elevated' -WorkingDirectory '%~dp0' -Verb RunAs" >nul 2>&1
    if not errorlevel 1 exit /b
    echo Could not get administrator rights - continuing without. The firewall may block your friends.
  )
)

rem 2) Go (the language the proxy is written in)
where go >nul 2>&1
if errorlevel 1 call :installgo
where go >nul 2>&1
if errorlevel 1 (
  echo.
  echo Go is not installed. Install it from https://go.dev/dl/ and run start.bat again.
  pause
  exit /b 1
)

rem 3) Build and run. If the proxy stops, it starts again after 5 seconds.
:build
echo.
echo Building the proxy...
go build -o AceProxy.exe .
if errorlevel 1 (
  echo.
  echo The build failed - see the error above.
  pause
  exit /b 1
)

echo.
echo Starting the proxy and the website (close this window to stop)...
echo.
AceProxy.exe
echo.
echo The proxy stopped. Starting again in 5 seconds...
timeout /t 5 /nobreak >nul
goto build

:installgo
echo Go is not installed. Trying to install it with winget...
where winget >nul 2>&1
if errorlevel 1 goto :eof
winget install -e --id GoLang.Go --accept-package-agreements --accept-source-agreements
if exist "%ProgramFiles%\Go\bin\go.exe" set "PATH=%PATH%;%ProgramFiles%\Go\bin"
goto :eof
