@echo off
setlocal
cd /d "%~dp0"
if not exist ".venv\Scripts\pythonw.exe" (
  echo Once SETUP.bat calistirin.
  pause
  exit /b 1
)
start "" ".venv\Scripts\pythonw.exe" -m vod.desktop_app --config config.json
