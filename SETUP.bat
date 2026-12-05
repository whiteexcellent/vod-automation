@echo off
setlocal
cd /d "%~dp0"
where python >nul 2>&1
if errorlevel 1 (
  echo Python 3.12 veya uzeri gerekli.
  pause
  exit /b 1
)
if not exist ".venv\Scripts\python.exe" python -m venv .venv
if errorlevel 1 exit /b 1
".venv\Scripts\python.exe" -m pip install -r requirements-obs.txt
if errorlevel 1 exit /b 1
if not exist config.json ".venv\Scripts\python.exe" -m vod.app init
if errorlevel 1 exit /b 1
".venv\Scripts\python.exe" -m vod.app doctor
if errorlevel 1 exit /b 1
echo Kurulum tamamlandi. README.md dosyasindaki ayarlari yapin.
pause
