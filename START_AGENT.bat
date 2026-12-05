@echo off
setlocal
cd /d "%~dp0"
if not exist ".venv\Scripts\python.exe" (
  echo Once SETUP.bat calistirin.
  pause
  exit /b 1
)
if not exist config.agent.json (
  echo config.agent.example.json dosyasini config.agent.json olarak kopyalayip duzenleyin.
  pause
  exit /b 1
)
".venv\Scripts\python.exe" -m vod.app --config config.agent.json agent
pause
