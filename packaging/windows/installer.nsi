Unicode true
Name "VOD Automation Studio"
RequestExecutionLevel user
CRCCheck force
SetCompressor /SOLID lzma
ShowInstDetails show
ShowUninstDetails show
InstallDir "$LOCALAPPDATA\Programs\VOD Automation Studio"
!include "MUI2.nsh"
!include "LogicLib.nsh"
!include "x64.nsh"

!ifndef BUNDLE
  !error "Define BUNDLE to the absolute staged distribution directory"
!endif
!ifndef OUTPUT
  !error "Define OUTPUT to the installer path"
!endif
!ifndef APP_VERSION
  !define APP_VERSION "0.3.2"
!endif

OutFile "${OUTPUT}"
VIProductVersion "${APP_VERSION}.0"
VIAddVersionKey "ProductName" "VOD Automation Studio"
VIAddVersionKey "FileDescription" "VOD Automation Studio per-user installer"
VIAddVersionKey "FileVersion" "${APP_VERSION}"
VIAddVersionKey "ProductVersion" "${APP_VERSION}"
VIAddVersionKey "LegalCopyright" "VOD Automation Studio contributors"

!define MUI_ABORTWARNING
!insertmacro MUI_PAGE_WELCOME
!insertmacro MUI_PAGE_INSTFILES
!define MUI_FINISHPAGE_RUN "$INSTDIR\vod-tray.exe"
!define MUI_FINISHPAGE_RUN_NOTCHECKED
!define MUI_FINISHPAGE_RUN_TEXT "Start VOD Automation Studio"
!insertmacro MUI_PAGE_FINISH
!insertmacro MUI_UNPAGE_CONFIRM
!insertmacro MUI_UNPAGE_INSTFILES
!insertmacro MUI_LANGUAGE "English"

Function .onInit
  ${IfNot} ${RunningX64}
    MessageBox MB_ICONSTOP "This package requires 64-bit Windows."
    Abort
  ${EndIf}
  SetShellVarContext current
  ; Deliberately fixed to a user-owned application folder. No /D override
  ; or administrator install. Data lives in a different directory.
  StrCpy $INSTDIR "$LOCALAPPDATA\Programs\VOD Automation Studio"
FunctionEnd

Section "Studio" SecStudio
  SetShellVarContext current
  ; Don't kill arbitrary processes or force-close jobs. The installed tray
  ; itself validates the executable path and waits for its Core to exit.
  IfFileExists "$INSTDIR\vod-tray.exe" 0 install_files
  ClearErrors
  ExecWait '"$INSTDIR\vod-tray.exe" --quit' $0
  ${If} ${Errors}
  ${OrIf} $0 != 0
    MessageBox MB_ICONSTOP "The installed tray could not shut down safely. Close it, then run setup again."
    SetErrorLevel 1
    Abort
  ${EndIf}
install_files:
  SetOverwrite on
  SetOutPath "$INSTDIR"
  File "${BUNDLE}\vod-core.exe"
  File "${BUNDLE}\vod-maintenance.exe"
  File "${BUNDLE}\vod-tray.exe"
  File "${BUNDLE}\vod-studio.exe"
  File "${BUNDLE}\README.txt"
  File "${BUNDLE}\FFMPEG.txt"
  File "${BUNDLE}\THIRD-PARTY-NOTICES.txt"
  File "${BUNDLE}\MANIFEST.json"
  File "${BUNDLE}\SHA256SUMS.txt"
  ; This is an application-owned static tree, not the user data directory.
  RMDir /r "$INSTDIR\web\dist"
  SetOutPath "$INSTDIR\web\dist"
  File /r "${BUNDLE}\web\dist\*.*"
  SetOutPath "$INSTDIR"
  WriteUninstaller "$INSTDIR\uninstall.exe"

  CreateDirectory "$SMPROGRAMS\VOD Automation Studio"
  CreateShortCut "$SMPROGRAMS\VOD Automation Studio\VOD Automation Studio.lnk" "$INSTDIR\vod-tray.exe"
  CreateShortCut "$SMPROGRAMS\VOD Automation Studio\Uninstall.lnk" "$INSTDIR\uninstall.exe"
  WriteRegStr HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\VODAutomationStudio" "DisplayName" "VOD Automation Studio"
  WriteRegStr HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\VODAutomationStudio" "DisplayVersion" "${APP_VERSION}"
  WriteRegStr HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\VODAutomationStudio" "InstallLocation" "$INSTDIR"
  WriteRegStr HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\VODAutomationStudio" "DisplayIcon" "$INSTDIR\vod-tray.exe"
  WriteRegStr HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\VODAutomationStudio" "UninstallString" '"$INSTDIR\uninstall.exe"'
  WriteRegDWORD HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\VODAutomationStudio" "NoModify" 1
  WriteRegDWORD HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\VODAutomationStudio" "NoRepair" 1
SectionEnd

Function un.onInit
  SetShellVarContext current
  StrCmp $INSTDIR "$LOCALAPPDATA\Programs\VOD Automation Studio" correct_dir
  MessageBox MB_ICONSTOP "Uninstaller must run from the original per-user installation."
  Abort
correct_dir:
FunctionEnd

Section "Uninstall"
  IfFileExists "$INSTDIR\vod-tray.exe" 0 remove_files
  ClearErrors
  ExecWait '"$INSTDIR\vod-tray.exe" --quit' $0
  ${If} ${Errors}
  ${OrIf} $0 != 0
    MessageBox MB_ICONSTOP "The installed tray could not shut down safely. Close it, then retry."
    SetErrorLevel 1
    Abort
  ${EndIf}
  ClearErrors
  ExecWait '"$INSTDIR\vod-tray.exe" --remove-autostart' $0
  ${If} ${Errors}
  ${OrIf} $0 != 0
    MessageBox MB_ICONSTOP "Could not remove the optional login entry. Retry before uninstalling."
    SetErrorLevel 1
    Abort
  ${EndIf}
remove_files:
  Delete "$SMPROGRAMS\VOD Automation Studio\VOD Automation Studio.lnk"
  Delete "$SMPROGRAMS\VOD Automation Studio\Uninstall.lnk"
  RMDir "$SMPROGRAMS\VOD Automation Studio"
  Delete "$INSTDIR\vod-core.exe"
  Delete "$INSTDIR\vod-maintenance.exe"
  Delete "$INSTDIR\vod-tray.exe"
  Delete "$INSTDIR\vod-studio.exe"
  Delete "$INSTDIR\README.txt"
  Delete "$INSTDIR\FFMPEG.txt"
  Delete "$INSTDIR\THIRD-PARTY-NOTICES.txt"
  Delete "$INSTDIR\MANIFEST.json"
  Delete "$INSTDIR\SHA256SUMS.txt"
  RMDir /r "$INSTDIR\web\dist"
  RMDir "$INSTDIR\web"
  Delete "$INSTDIR\uninstall.exe"
  RMDir "$INSTDIR"
  DeleteRegKey HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\VODAutomationStudio"
  ; All data, SQLite files, OAuth blobs, and local media remain untouched.
SectionEnd
