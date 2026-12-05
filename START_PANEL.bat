@echo off
setlocal
cd /d "%~dp0"
if not exist ".venv\Scripts\python.exe" (
  echo Once SETUP.bat calistirin.
  pause
  exit /b 1
)
".venv\Scripts\python.exe" -m vod.app serve
pause
