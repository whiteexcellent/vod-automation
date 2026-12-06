@echo off
setlocal
cd /d "%~dp0"
if not exist ".venv\Scripts\python.exe" (
  echo Once SETUP.bat calistirin.
  pause
  exit /b 1
)
if not exist "config.sample.json" (
  ".venv\Scripts\python.exe" -m vod.app init-sample
  if errorlevel 1 (
    pause
    exit /b 1
  )
)
echo Kucuk deneme paneli aciliyor. Adres asagida gosterilir; /maintenance sayfasini acin.
echo Ana yayin kuyrugu bu profilde calismaz.
".venv\Scripts\python.exe" -m vod.app --config config.sample.json serve
pause
