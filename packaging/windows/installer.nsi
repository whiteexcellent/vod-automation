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
Var SetupGuard
Var CoreSetupGuard
Var CheckCount

; NSIS can report a mutation failure without terminating the section. Never
; advance to the next operation or show a success finish page after one.
!macro RequireSetupSuccess STEP
  ${If} ${Errors}
    DetailPrint "$(SetupMutationFailed) ${STEP}"
    MessageBox MB_ICONSTOP "$(SetupMutationFailed) ${STEP}" /SD IDOK
    SetErrorLevel 1
    Abort
  ${EndIf}
!macroend

; Required removal is idempotent: a missing file is OK, an inaccessible
; file or a file that remains after Delete is not. Do not use /REBOOTOK.
!macro DeleteKnownFile PATH
  !insertmacro CheckPlainPath "${PATH}"
  ${If} $0 != -1
    ClearErrors
    Delete "${PATH}"
    !insertmacro RequireSetupSuccess "${PATH}"
    !insertmacro CheckPlainPath "${PATH}"
    ${If} $0 != -1
      SetErrors
      !insertmacro RequireSetupSuccess "${PATH}"
    ${EndIf}
  ${EndIf}
!macroend

; Only the fixed uninstall registration is owned by setup. Probe native
; status rather than treating all registry read failures as 'not found'.
!macro RemoveUninstallRegistration
  System::Call 'advapi32::RegOpenKeyExW(p 0x80000001, w "Software\Microsoft\Windows\CurrentVersion\Uninstall\VODAutomationStudio", i 0, i 0x20019, *p.r0) i.r1'
  ${If} $1 == 0
    System::Call 'advapi32::RegCloseKey(p r0)'
    ClearErrors
    DeleteRegKey HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\VODAutomationStudio"
    !insertmacro RequireSetupSuccess "$(SetupRegistration)"
  ${ElseIf} $1 != 2
  ${AndIf} $1 != 3
    SetErrors
    !insertmacro RequireSetupSuccess "$(SetupRegistration)"
  ${EndIf}
  System::Call 'advapi32::RegOpenKeyExW(p 0x80000001, w "Software\Microsoft\Windows\CurrentVersion\Uninstall\VODAutomationStudio", i 0, i 0x20019, *p.r0) i.r1'
  ${If} $1 == 0
    System::Call 'advapi32::RegCloseKey(p r0)'
  ${EndIf}
  ${If} $1 != 2
  ${AndIf} $1 != 3
    SetErrors
    !insertmacro RequireSetupSuccess "$(SetupRegistration)"
  ${EndIf}
!macroend

; Hold the exact tray mutex from the final quiescence check until all
; application files have been written/removed. A competing tray wins or
; setup wins; neither is allowed to run concurrently with setup.
!macro AcquireSetupGuard
  System::Call 'kernel32::CreateMutexW(p 0, i 1, w "Local\VODAutomationStudio.Tray.v1") p.r0 ?e'
  Pop $1
  ${If} $0 == 0
  ${OrIf} $1 == 183 ; ERROR_ALREADY_EXISTS
    ${If} $0 != 0
      System::Call 'kernel32::CloseHandle(p r0)'
    ${EndIf}
    MessageBox MB_ICONSTOP "$(SetupTrayBusy)" /SD IDOK
    SetErrorLevel 1
    Abort
  ${EndIf}
  StrCpy $SetupGuard $0
  ; The Core/maintenance data-lock code observes this independent guard.
  System::Call 'kernel32::CreateMutexW(p 0, i 1, w "Local\VODAutomationStudio.Setup.v1") p.r0 ?e'
  Pop $1
  ${If} $0 == 0
  ${OrIf} $1 == 183
    ${If} $0 != 0
      System::Call 'kernel32::CloseHandle(p r0)'
    ${EndIf}
    System::Call 'kernel32::ReleaseMutex(p $SetupGuard)'
    System::Call 'kernel32::CloseHandle(p $SetupGuard)'
    StrCpy $SetupGuard 0
    MessageBox MB_ICONSTOP "$(SetupBusy)" /SD IDOK
    SetErrorLevel 1
    Abort
  ${EndIf}
  StrCpy $CoreSetupGuard $0
!macroend

!macro ReleaseSetupGuard
  System::Call 'kernel32::ReleaseMutex(p $CoreSetupGuard)'
  System::Call 'kernel32::CloseHandle(p $CoreSetupGuard)'
  StrCpy $CoreSetupGuard 0
  System::Call 'kernel32::ReleaseMutex(p $SetupGuard)'
  System::Call 'kernel32::CloseHandle(p $SetupGuard)'
  StrCpy $SetupGuard 0
!macroend

!macro CheckPlainDirectory PATH
  !insertmacro CheckPlainPath "${PATH}"
  ${If} $0 != -1
    IntOp $1 $0 & 0x10
    ${If} $1 == 0
      MessageBox MB_ICONSTOP "$(SetupExpectedDirectory) ${PATH}" /SD IDOK
      SetErrorLevel 1
      Abort
    ${EndIf}
  ${EndIf}
!macroend

; Reject linked files as well as reparse points. A write probe never
; truncates the file. BY_HANDLE_FILE_INFORMATION has 13 DWORD fields;
; NumberOfLinks is field 10 (zero-based).
!macro CheckPlainFile PATH ACCESS SHARE
  !insertmacro CheckPlainPath "${PATH}"
  ${If} $0 != -1
    Push $R0
    Push $R1
    System::Call 'kernel32::CreateFileW(w "${PATH}", i ${ACCESS}, i ${SHARE}, p 0, i 3, i 0x00200080, p 0) p.r0'
    ${If} $0 == -1
      MessageBox MB_ICONSTOP "$(SetupFileLocked) ${PATH}" /SD IDOK
      SetErrorLevel 1
      Abort
    ${EndIf}
    StrCpy $R0 $0
    System::Alloc 52
    Pop $R1
    System::Call 'kernel32::GetFileInformationByHandle(p $R0, p $R1) i.r0'
    ${If} $0 == 0
      System::Free $R1
      System::Call 'kernel32::CloseHandle(p $R0)'
      MessageBox MB_ICONSTOP "$(SetupFileIdentity) ${PATH}" /SD IDOK
      SetErrorLevel 1
      Abort
    ${EndIf}
    System::Call '*$R1(i.r0,i,i,i,i,i,i,i,i,i,i.r1,i,i)'
    System::Free $R1
    System::Call 'kernel32::CloseHandle(p $R0)'
    Pop $R1
    Pop $R0
    IntOp $0 $0 & 0x410
    ${If} $0 != 0
    ${OrIf} $1 != 1
      MessageBox MB_ICONSTOP "$(SetupAliasedFile) ${PATH}" /SD IDOK
      SetErrorLevel 1
      Abort
    ${EndIf}
  ${EndIf}
!macroend

; Missing files are allowed for a first install/partial installation.
; Never write through an existing reparse point or ignore access errors.
!macro CheckPlainPath PATH
  System::Call 'kernel32::GetFileAttributesW(w "${PATH}") i.r0 ?e'
  Pop $1
  ${If} $0 == -1
    ${If} $1 != 2
    ${AndIf} $1 != 3
      MessageBox MB_ICONSTOP "$(SetupInspectPath) ${PATH}" /SD IDOK
      SetErrorLevel 1
      Abort
    ${EndIf}
  ${Else}
    IntOp $1 $0 & 0x400 ; FILE_ATTRIBUTE_REPARSE_POINT
    ${If} $1 != 0
      MessageBox MB_ICONSTOP "$(SetupIndirectPath) ${PATH}" /SD IDOK
      SetErrorLevel 1
      Abort
    ${EndIf}
  ${EndIf}
!macroend

; An independently started Core/Studio/maintenance executable can run on
; an arbitrary port. A write-access/no-sharing probe rejects a mapped
; executable without stopping it. This runs before any bundle writes.
!macro CheckIdleBinary NAME
  !insertmacro CheckPlainFile "$INSTDIR\${NAME}" 0x40000000 0
!macroend

!macro CheckInstallPaths
  !insertmacro CheckPlainDirectory "$LOCALAPPDATA"
  !insertmacro CheckPlainDirectory "$LOCALAPPDATA\Programs"
  !insertmacro CheckPlainDirectory "$INSTDIR"
  !insertmacro CheckPlainDirectory "$INSTDIR\web"
  !insertmacro CheckPlainDirectory "$INSTDIR\web\dist"
  !insertmacro CheckPlainDirectory "$INSTDIR\web\dist\assets"
  !insertmacro CheckPlainFile "$INSTDIR\web\dist\index.html" 0x80 7
  !insertmacro CheckPlainFile "$INSTDIR\README.txt" 0x80 7
  !insertmacro CheckPlainFile "$INSTDIR\FFMPEG.txt" 0x80 7
  !insertmacro CheckPlainFile "$INSTDIR\THIRD-PARTY-NOTICES.txt" 0x80 7
  !insertmacro CheckPlainFile "$INSTDIR\SBOM.json" 0x80 7
  !insertmacro CheckPlainFile "$INSTDIR\MANIFEST.json" 0x80 7
  !insertmacro CheckPlainFile "$INSTDIR\SHA256SUMS.txt" 0x80 7
  !insertmacro CheckPlainFile "$INSTDIR\uninstall.exe" 0x80 7
  !insertmacro CheckPlainFile "$INSTDIR\vod-tray.exe" 0x80 7
!macroend

!macro CheckShortcutPaths
  ${If} $SMPROGRAMS == ""
    SetErrors
    !insertmacro RequireSetupSuccess "$(SetupShortcuts)"
  ${EndIf}
  !insertmacro CheckPlainDirectory "$SMPROGRAMS"
  !insertmacro CheckPlainDirectory "$SMPROGRAMS\VOD Automation Studio"
  !insertmacro CheckPlainFile "$SMPROGRAMS\VOD Automation Studio\VOD Automation Studio.lnk" 0x80 7
  !insertmacro CheckPlainFile "$SMPROGRAMS\VOD Automation Studio\Uninstall.lnk" 0x80 7
!macroend

; SectionGetSize reports the uncompressed package size in KiB. This is a
; conservative application-volume lower bound, not a media capacity check.
; GetDiskFreeSpaceEx returns the caller's available quota as a 64-bit value.
!macro CheckInstallSpace SECTION
  SectionGetSize ${SECTION} $2
  ${If} $2 <= 0
    MessageBox MB_ICONSTOP "$(SetupDiskUnknown)" /SD IDOK
    SetErrorLevel 1
    Abort
  ${EndIf}
  System::Call 'kernel32::GetDiskFreeSpaceExW(w "$LOCALAPPDATA", *l.r0, p 0, p 0) i.r1'
  ${If} $1 == 0
    MessageBox MB_ICONSTOP "$(SetupDiskUnknown)" /SD IDOK
    SetErrorLevel 1
    Abort
  ${EndIf}
  System::Int64Op $2 * 1024
  Pop $2
  System::Int64Op $0 < $2
  Pop $1
  ${If} $1 != 0
    MessageBox MB_ICONSTOP "$(SetupDiskInsufficient)" /SD IDOK
    SetErrorLevel 1
    Abort
  ${EndIf}
!macroend

!macro CheckIdleBinaries
  !insertmacro CheckIdleBinary "vod-core.exe"
  !insertmacro CheckIdleBinary "vod-maintenance.exe"
  !insertmacro CheckIdleBinary "vod-studio.exe"
  !insertmacro CheckIdleBinary "vod-tray.exe"
!macroend

; Check descendants of the existing static tree before extracting. Never
; delete unknown files. An upgrade also refuses unexpected content so old
; custom data cannot silently become part of the new served web tree.
!macro UnexpectedWebContent
  MessageBox MB_ICONSTOP "$(SetupUnexpectedWeb)" /SD IDOK
  SetErrorLevel 1
  Abort
!macroend

!macro DefineCheckWebTree PREFIX
Function ${PREFIX}CheckWebTree
  Exch $2
  Push $3
  Push $4
  ClearErrors
  FindFirst $3 $4 "$2\*.*"
  ${If} ${Errors}
    MessageBox MB_ICONSTOP "$(SetupInspectWeb) $2" /SD IDOK
    SetErrorLevel 1
    Abort
  ${EndIf}
  ${Do}
    ${If} $4 != "."
    ${AndIf} $4 != ".."
      IntOp $CheckCount $CheckCount + 1
      StrLen $1 "$2\$4"
      ${If} $CheckCount > 10000
      ${OrIf} $1 > 800
        MessageBox MB_ICONSTOP "$(SetupWebLimit)" /SD IDOK
        SetErrorLevel 1
        Abort
      ${EndIf}
      !insertmacro CheckPlainPath "$2\$4"
      ${If} $0 == -1
        MessageBox MB_ICONSTOP "$(SetupWebChanged)" /SD IDOK
        SetErrorLevel 1
        Abort
      ${EndIf}
      IntOp $1 $0 & 0x10
      !if "${PREFIX}" == ""
        ${If} $1 != 0
          ${If} $2 != "$INSTDIR\web\dist"
          ${OrIf} $4 != "assets"
            !insertmacro UnexpectedWebContent
          ${EndIf}
        ${ElseIf} $2 == "$INSTDIR\web\dist"
          ${If} $4 != "index.html"
            !insertmacro UnexpectedWebContent
          ${EndIf}
        ${Else}
          ; Existing shipped Vite assets are flat index-*.js/css files plus
          ; the exact generated admin-media-worker-<16 lowercase hex>.js family.
          StrCpy $0 $4 6
          ${If} $0 == "index-"
            StrCpy $0 $4 3 -3
            ${If} $0 != ".js"
              StrCpy $0 $4 4 -4
              ${If} $0 != ".css"
                !insertmacro UnexpectedWebContent
              ${EndIf}
            ${EndIf}
          ${Else}
            StrCpy $0 $4 19
            StrCmpS $0 "admin-media-worker-" 0 admin_worker_invalid
            StrLen $0 $4
            IntCmp $0 38 0 admin_worker_invalid admin_worker_invalid
            StrCpy $0 $4 3 -3
            StrCmpS $0 ".js" 0 admin_worker_invalid
            Push $5
            Push $6
            StrCpy $5 19
            ${Do}
              StrCpy $6 $4 1 $5
              StrCmpS $6 "0" admin_worker_hex
              StrCmpS $6 "1" admin_worker_hex
              StrCmpS $6 "2" admin_worker_hex
              StrCmpS $6 "3" admin_worker_hex
              StrCmpS $6 "4" admin_worker_hex
              StrCmpS $6 "5" admin_worker_hex
              StrCmpS $6 "6" admin_worker_hex
              StrCmpS $6 "7" admin_worker_hex
              StrCmpS $6 "8" admin_worker_hex
              StrCmpS $6 "9" admin_worker_hex
              StrCmpS $6 "a" admin_worker_hex
              StrCmpS $6 "b" admin_worker_hex
              StrCmpS $6 "c" admin_worker_hex
              StrCmpS $6 "d" admin_worker_hex
              StrCmpS $6 "e" admin_worker_hex
              StrCmpS $6 "f" admin_worker_hex admin_worker_invalid
              admin_worker_hex:
              IntOp $5 $5 + 1
            ${LoopWhile} $5 < 35
            Pop $6
            Pop $5
            Goto admin_worker_valid
            admin_worker_invalid:
            !insertmacro UnexpectedWebContent
            admin_worker_valid:
          ${EndIf}
        ${EndIf}
      !endif
      ${If} $1 != 0
        Push "$2\$4"
        Call ${PREFIX}CheckWebTree
      ${Else}
        !insertmacro CheckPlainFile "$2\$4" 0x80 7
      ${EndIf}
    ${EndIf}
    ClearErrors
    FindNext $3 $4
  ${LoopUntil} ${Errors}
  FindClose $3
  ClearErrors
  Pop $4
  Pop $3
  Pop $2
FunctionEnd
!macroend

!macro CheckWebTree PREFIX
  !insertmacro CheckPlainDirectory "$INSTDIR\web\dist"
  ${If} $0 != -1
    StrCpy $CheckCount 0
    Push "$INSTDIR\web\dist"
    Call ${PREFIX}CheckWebTree
  ${EndIf}
!macroend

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
!define MUI_LANGDLL_ALLLANGUAGES
!define MUI_LANGDLL_WINDOWTITLE "Setup language / Kurulum dili"
!define MUI_LANGDLL_INFO "Select a language / Dil seçin"
!define MUI_WELCOMEPAGE_TEXT "$(SetupWelcome)"
!insertmacro MUI_PAGE_WELCOME
Page custom SetupReview
!insertmacro MUI_PAGE_INSTFILES
!define MUI_FINISHPAGE_RUN "$INSTDIR\vod-tray.exe"
!define MUI_FINISHPAGE_RUN_NOTCHECKED
!define MUI_FINISHPAGE_RUN_TEXT "$(SetupLaunch)"
!define MUI_FINISHPAGE_TEXT "$(SetupFinish)"
!insertmacro MUI_PAGE_FINISH
!define MUI_UNCONFIRMPAGE_TEXT_TOP "$(SetupUninstallConfirm)"
!insertmacro MUI_UNPAGE_CONFIRM
!insertmacro MUI_UNPAGE_INSTFILES
!insertmacro MUI_LANGUAGE "English"
!insertmacro MUI_LANGUAGE "Turkish"

; Every project-specific wizard/guard string has both languages.
; Keep both languages available on any Windows system code page.
LangString SetupWelcome ${LANG_ENGLISH} "Install or update Studio for your Windows user. No administrator rights or downloads are required.$\r$\n$\r$\nClose active Studio jobs and separately started Core, Studio and maintenance processes before proceeding.$\r$\n$\r$\nContinue to review the fixed application folder and data policy."
LangString SetupWelcome ${LANG_TURKISH} "Studio'yu Windows kullanıcınız için kurun veya güncelleyin. Yönetici izni veya indirme gerekmez.$\r$\n$\r$\nDevam etmeden önce etkin Studio görevlerini ve ayrı başlatılan Core, Studio ve bakım süreçlerini kapatın.$\r$\n$\r$\nSabit uygulama dizinini ve veri politikasını görmek için ilerleyin."

LangString SetupReviewTitle ${LANG_ENGLISH} "Review installation"
LangString SetupReviewTitle ${LANG_TURKISH} "Kurulumu gözden geçirin"

LangString SetupReviewSubtitle ${LANG_ENGLISH} "Per-user offline setup or upgrade"
LangString SetupReviewSubtitle ${LANG_TURKISH} "Kullanıcıya özel çevrimdışı kurulum veya güncelleme"

LangString SetupAppFolder ${LANG_ENGLISH} "Application folder (fixed):"
LangString SetupAppFolder ${LANG_TURKISH} "Uygulama dizini (sabit):"

LangString SetupDataFolder ${LANG_ENGLISH} "Default data folder (kept separate):"
LangString SetupDataFolder ${LANG_TURKISH} "Varsayılan veri dizini (ayrı tutulur):"

LangString SetupComponents ${LANG_ENGLISH} "Includes Studio, Tray, Core, maintenance, web files and Start menu shortcuts. No desktop shortcut or login startup is added."
LangString SetupComponents ${LANG_TURKISH} "Studio, Tray, Core, bakım aracı, web dosyaları ve Başlat menüsü kısayolları dahildir. Masaüstü kısayolu veya otomatik başlatma eklenmez."

LangString SetupDependencies ${LANG_ENGLISH} "FFmpeg, FFprobe and WebView2 are not installed here. Check Local setup diagnostics in the tray later. No WebView2? Use the browser option."
LangString SetupDependencies ${LANG_TURKISH} "FFmpeg, FFprobe ve WebView2 burada kurulmaz. Sonra tepsi menüsünde yerel kurulum tanılamasını açın. WebView2 yoksa tarayıcıyı kullanın."

LangString SetupStorage ${LANG_ENGLISH} "Setup checks free space for the application payload before writing. Media capacity and runtime compatibility are not certified. Back up your data separately."
LangString SetupStorage ${LANG_TURKISH} "Kurulum yazmadan önce uygulama dosyaları için boş alanı denetler. Medya kapasitesi ve çalışma uyumu doğrulanmaz. Verilerinizi ayrı yedekleyin."

LangString SetupDiskUnknown ${LANG_ENGLISH} "Setup could not determine the application volume's available space or the package size. No application files have been written by this attempt."
LangString SetupDiskUnknown ${LANG_TURKISH} "Kurulum uygulama birimindeki boş alanı veya paket boyutunu belirleyemedi. Bu denemede uygulama dosyaları yazılmadı."

LangString SetupDiskInsufficient ${LANG_ENGLISH} "Insufficient free space for the application payload. Free space or cancel setup; media capacity is a separate check."
LangString SetupDiskInsufficient ${LANG_TURKISH} "Uygulama dosyaları için boş alan yetersiz. Alan açın veya kurulumu iptal edin; medya kapasitesi ayrı denetlenir."

LangString SetupMutationFailed ${LANG_ENGLISH} "Setup could not complete this operation. Changes already made may remain; review the details and retry with Studio closed:"
LangString SetupMutationFailed ${LANG_TURKISH} "Kurulum bu işlemi tamamlayamadı. Yapılan değişiklikler kalabilir; ayrıntıları inceleyin ve Studio kapalıyken yeniden deneyin:"

LangString SetupRegistration ${LANG_ENGLISH} "Windows uninstall registration"
LangString SetupRegistration ${LANG_TURKISH} "Windows kaldırma kaydı"

LangString SetupShortcuts ${LANG_ENGLISH} "Start menu shortcuts"
LangString SetupShortcuts ${LANG_TURKISH} "Başlat menüsü kısayolları"

LangString SetupFinish ${LANG_ENGLISH} "Studio setup has finished. Start Studio now only if you select the box below, or open it later from the Start menu. Check local media tools before using the editor."
LangString SetupFinish ${LANG_TURKISH} "Studio kurulumu tamamlandı. Şimdi açmak için aşağıdaki kutuyu işaretleyin veya daha sonra Başlat menüsünden açın. Editörü kullanmadan önce yerel medya araçlarını kontrol edin."

LangString SetupLaunch ${LANG_ENGLISH} "Start VOD Automation Studio now"
LangString SetupLaunch ${LANG_TURKISH} "VOD Automation Studio'yu şimdi aç"

LangString SetupUninstallConfirm ${LANG_ENGLISH} "Remove installed application files and shortcuts. Data, local media and credentials are retained. Old hashed web assets and other unknown files may remain."
LangString SetupUninstallConfirm ${LANG_TURKISH} "Kurulu uygulama dosyaları ve kısayollar kaldırılır. Veriler, yerel medya ve kimlik bilgileri korunur. Eski özetli web dosyaları ve diğer bilinmeyen dosyalar kalabilir."

LangString SetupTrayBusy ${LANG_ENGLISH} "A tray or another setup operation is still running. Close it before retrying."
LangString SetupTrayBusy ${LANG_TURKISH} "Tepsi uygulaması veya başka bir kurulum işlemi hâlâ çalışıyor. Yeniden denemeden önce kapatın."

LangString SetupBusy ${LANG_ENGLISH} "Another setup operation is still running."
LangString SetupBusy ${LANG_TURKISH} "Başka bir kurulum işlemi hâlâ çalışıyor."

LangString SetupExpectedDirectory ${LANG_ENGLISH} "Expected an application directory:"
LangString SetupExpectedDirectory ${LANG_TURKISH} "Bir uygulama dizini bekleniyordu:"

LangString SetupFileLocked ${LANG_ENGLISH} "Application file is running, locked or cannot be safely inspected:"
LangString SetupFileLocked ${LANG_TURKISH} "Uygulama dosyası çalışıyor, kilitli veya güvenle incelenemiyor:"

LangString SetupFileIdentity ${LANG_ENGLISH} "Could not verify the identity of:"
LangString SetupFileIdentity ${LANG_TURKISH} "Dosya kimliği doğrulanamadı:"

LangString SetupAliasedFile ${LANG_ENGLISH} "Setup refuses an indirect or aliased application file:"
LangString SetupAliasedFile ${LANG_TURKISH} "Kurulum dolaylı veya başka bir adla bağlantılı uygulama dosyasını reddetti:"

LangString SetupInspectPath ${LANG_ENGLISH} "Could not safely inspect the application path:"
LangString SetupInspectPath ${LANG_TURKISH} "Uygulama yolu güvenle incelenemedi:"

LangString SetupIndirectPath ${LANG_ENGLISH} "Setup refuses an indirect application path:"
LangString SetupIndirectPath ${LANG_TURKISH} "Kurulum dolaylı bir uygulama yolunu reddetti:"

LangString SetupUnexpectedWeb ${LANG_ENGLISH} "Unexpected content in the Studio web directory. Preserve and move your own files out of web/dist before upgrading."
LangString SetupUnexpectedWeb ${LANG_TURKISH} "Studio web dizininde beklenmeyen içerik var. Güncellemeden önce kendi dosyalarınızı koruyarak web/dist dışına taşıyın."

LangString SetupInspectWeb ${LANG_ENGLISH} "Could not inspect the existing Studio web directory:"
LangString SetupInspectWeb ${LANG_TURKISH} "Mevcut Studio web dizini incelenemedi:"

LangString SetupWebLimit ${LANG_ENGLISH} "Existing Studio web tree exceeds the safe setup inspection limit. Preserve your files separately before retrying."
LangString SetupWebLimit ${LANG_TURKISH} "Mevcut Studio web dizini güvenli inceleme sınırını aşıyor. Yeniden denemeden önce dosyalarınızı ayrı bir yerde koruyun."

LangString SetupWebChanged ${LANG_ENGLISH} "Existing Studio web tree changed during inspection."
LangString SetupWebChanged ${LANG_TURKISH} "Mevcut Studio web dizini inceleme sırasında değişti."

LangString SetupX64Required ${LANG_ENGLISH} "This package requires 64-bit Windows."
LangString SetupX64Required ${LANG_TURKISH} "Bu paket 64 bit Windows gerektirir."

LangString SetupTrayQuitFailed ${LANG_ENGLISH} "The installed tray could not shut down safely. Close it, then run setup again."
LangString SetupTrayQuitFailed ${LANG_TURKISH} "Kurulu tepsi uygulaması güvenle kapatılamadı. Uygulamayı kapatıp kurulumu yeniden çalıştırın."

LangString SetupWrongUninstallDir ${LANG_ENGLISH} "Uninstaller must run from the original per-user installation."
LangString SetupWrongUninstallDir ${LANG_TURKISH} "Kaldırıcı ilk kullanıcıya özel kurulum dizininden çalıştırılmalıdır."

LangString SetupTrayQuitFailedUn ${LANG_ENGLISH} "The installed tray could not shut down safely. Close it, then retry."
LangString SetupTrayQuitFailedUn ${LANG_TURKISH} "Kurulu tepsi uygulaması güvenle kapatılamadı. Uygulamayı kapatıp yeniden deneyin."

LangString SetupAutostartRemoveFailed ${LANG_ENGLISH} "Could not remove the optional login entry. Retry before uninstalling."
LangString SetupAutostartRemoveFailed ${LANG_TURKISH} "İsteğe bağlı oturumda başlangıç kaydı kaldırılamadı. Kaldırmadan önce yeniden deneyin."

LangString SetupSectionName ${LANG_ENGLISH} "Studio"
LangString SetupSectionName ${LANG_TURKISH} "Studio"

; Display the fixed safe paths without offering an override or writing data.
Function SetupReview
  !insertmacro MUI_HEADER_TEXT "$(SetupReviewTitle)" "$(SetupReviewSubtitle)"
  nsDialogs::Create 1018
  Pop $0
  ${If} $0 == error
    Abort
  ${EndIf}
  ${NSD_CreateLabel} 0u 0u 100% 10u "$(SetupAppFolder)"
  Pop $0
  ${NSD_CreateText} 0u 10u 100% 13u "$INSTDIR"
  Pop $0
  SendMessage $0 ${EM_SETREADONLY} 1 0
  ${NSD_CreateLabel} 0u 27u 100% 10u "$(SetupDataFolder)"
  Pop $0
  ${NSD_CreateText} 0u 37u 100% 13u "$LOCALAPPDATA\VODAutomationStudio\data"
  Pop $0
  SendMessage $0 ${EM_SETREADONLY} 1 0
  ${NSD_CreateLabel} 0u 54u 100% 24u "$(SetupComponents)"
  Pop $0
  ${NSD_CreateLabel} 0u 81u 100% 26u "$(SetupDependencies)"
  Pop $0
  ${NSD_CreateLabel} 0u 110u 100% 27u "$(SetupStorage)"
  Pop $0
  nsDialogs::Show
FunctionEnd

!insertmacro DefineCheckWebTree ""
!insertmacro DefineCheckWebTree "un."

Function .onInit
  !insertmacro MUI_LANGDLL_DISPLAY
  ${IfNot} ${RunningX64}
    MessageBox MB_ICONSTOP "$(SetupX64Required)"
    Abort
  ${EndIf}
  SetShellVarContext current
  ; Deliberately fixed to a user-owned application folder. No /D override
  ; or administrator install. Data lives in a different directory.
  StrCpy $INSTDIR "$LOCALAPPDATA\Programs\VOD Automation Studio"
FunctionEnd

Section "$(SetupSectionName)" SecStudio
  SetShellVarContext current
  !insertmacro CheckInstallPaths
  !insertmacro CheckShortcutPaths
  !insertmacro CheckInstallSpace ${SecStudio}
  ; Don't kill arbitrary processes or force-close jobs. The installed tray
  ; itself validates the executable path and waits for its Core to exit.
  IfFileExists "$INSTDIR\vod-tray.exe" 0 install_files
  ClearErrors
  ExecWait '"$INSTDIR\vod-tray.exe" --quit' $0
  ${If} ${Errors}
  ${OrIf} $0 != 0
    MessageBox MB_ICONSTOP "$(SetupTrayQuitFailed)"
    SetErrorLevel 1
    Abort
  ${EndIf}
install_files:
  !insertmacro AcquireSetupGuard
  !insertmacro CheckInstallPaths
  !insertmacro CheckIdleBinaries
  !insertmacro CheckWebTree ""
  !insertmacro CheckShortcutPaths
  !insertmacro CheckInstallSpace ${SecStudio}
  ; 'try' sets the error flag on an overwrite failure, without Ignore.
  SetOverwrite try
  ClearErrors
  SetOutPath "$INSTDIR"
  !insertmacro RequireSetupSuccess "$INSTDIR"
  ClearErrors
  File "${BUNDLE}\vod-core.exe"
  !insertmacro RequireSetupSuccess "$INSTDIR\vod-core.exe"
  ClearErrors
  File "${BUNDLE}\vod-maintenance.exe"
  !insertmacro RequireSetupSuccess "$INSTDIR\vod-maintenance.exe"
  ClearErrors
  File "${BUNDLE}\vod-tray.exe"
  !insertmacro RequireSetupSuccess "$INSTDIR\vod-tray.exe"
  ClearErrors
  File "${BUNDLE}\vod-studio.exe"
  !insertmacro RequireSetupSuccess "$INSTDIR\vod-studio.exe"
  ClearErrors
  File "${BUNDLE}\README.txt"
  !insertmacro RequireSetupSuccess "$INSTDIR\README.txt"
  ClearErrors
  File "${BUNDLE}\FFMPEG.txt"
  !insertmacro RequireSetupSuccess "$INSTDIR\FFMPEG.txt"
  ClearErrors
  File "${BUNDLE}\THIRD-PARTY-NOTICES.txt"
  !insertmacro RequireSetupSuccess "$INSTDIR\THIRD-PARTY-NOTICES.txt"
  ClearErrors
  File "${BUNDLE}\SBOM.json"
  !insertmacro RequireSetupSuccess "$INSTDIR\SBOM.json"
  ClearErrors
  File "${BUNDLE}\MANIFEST.json"
  !insertmacro RequireSetupSuccess "$INSTDIR\MANIFEST.json"
  ClearErrors
  File "${BUNDLE}\SHA256SUMS.txt"
  !insertmacro RequireSetupSuccess "$INSTDIR\SHA256SUMS.txt"
  ; Retain old hashed static assets. The preflight rejects unknown files
  ; in web/dist; older custom data must be preserved elsewhere first.
  ClearErrors
  SetOutPath "$INSTDIR\web\dist"
  !insertmacro RequireSetupSuccess "$INSTDIR\web\dist"
  ClearErrors
  File /r "${BUNDLE}\web\dist\*.*"
  !insertmacro RequireSetupSuccess "$INSTDIR\web\dist"
  ClearErrors
  SetOutPath "$INSTDIR"
  !insertmacro RequireSetupSuccess "$INSTDIR"
  ClearErrors
  WriteUninstaller "$INSTDIR\uninstall.exe"
  !insertmacro RequireSetupSuccess "$INSTDIR\uninstall.exe"

  ClearErrors
  CreateDirectory "$SMPROGRAMS\VOD Automation Studio"
  !insertmacro RequireSetupSuccess "$(SetupShortcuts)"
  ClearErrors
  CreateShortCut "$SMPROGRAMS\VOD Automation Studio\VOD Automation Studio.lnk" "$INSTDIR\vod-tray.exe"
  !insertmacro RequireSetupSuccess "$(SetupShortcuts)"
  ClearErrors
  CreateShortCut "$SMPROGRAMS\VOD Automation Studio\Uninstall.lnk" "$INSTDIR\uninstall.exe"
  !insertmacro RequireSetupSuccess "$(SetupShortcuts)"
  ; Do not advertise a new version before the payload and metadata succeed.
  ClearErrors
  WriteRegStr HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\VODAutomationStudio" "DisplayName" "VOD Automation Studio"
  !insertmacro RequireSetupSuccess "$(SetupRegistration)"
  ClearErrors
  WriteRegStr HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\VODAutomationStudio" "InstallLocation" "$INSTDIR"
  !insertmacro RequireSetupSuccess "$(SetupRegistration)"
  ClearErrors
  WriteRegStr HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\VODAutomationStudio" "DisplayIcon" "$INSTDIR\vod-tray.exe"
  !insertmacro RequireSetupSuccess "$(SetupRegistration)"
  ClearErrors
  WriteRegStr HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\VODAutomationStudio" "UninstallString" '"$INSTDIR\uninstall.exe"'
  !insertmacro RequireSetupSuccess "$(SetupRegistration)"
  ClearErrors
  WriteRegDWORD HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\VODAutomationStudio" "NoModify" 1
  !insertmacro RequireSetupSuccess "$(SetupRegistration)"
  ClearErrors
  WriteRegDWORD HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\VODAutomationStudio" "NoRepair" 1
  !insertmacro RequireSetupSuccess "$(SetupRegistration)"
  ClearErrors
  WriteRegStr HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\VODAutomationStudio" "DisplayVersion" "${APP_VERSION}"
  !insertmacro RequireSetupSuccess "$(SetupRegistration)"
  !insertmacro ReleaseSetupGuard
SectionEnd

Function un.onInit
  SetShellVarContext current
  !insertmacro MUI_UNGETLANGUAGE
  StrCmp $INSTDIR "$LOCALAPPDATA\Programs\VOD Automation Studio" correct_dir
  MessageBox MB_ICONSTOP "$(SetupWrongUninstallDir)"
  Abort
correct_dir:
FunctionEnd

Section "Uninstall"
  !insertmacro CheckInstallPaths
  !insertmacro CheckShortcutPaths
  IfFileExists "$INSTDIR\vod-tray.exe" 0 remove_files
  ClearErrors
  ExecWait '"$INSTDIR\vod-tray.exe" --quit' $0
  ${If} ${Errors}
  ${OrIf} $0 != 0
    MessageBox MB_ICONSTOP "$(SetupTrayQuitFailedUn)"
    SetErrorLevel 1
    Abort
  ${EndIf}
remove_files:
  !insertmacro AcquireSetupGuard
  !insertmacro CheckInstallPaths
  !insertmacro CheckIdleBinaries
  !insertmacro CheckWebTree "un."
  !insertmacro CheckShortcutPaths
  IfFileExists "$INSTDIR\vod-tray.exe" 0 skip_autostart
  ClearErrors
  ExecWait '"$INSTDIR\vod-tray.exe" --remove-autostart' $0
  ${If} ${Errors}
  ${OrIf} $0 != 0
    MessageBox MB_ICONSTOP "$(SetupAutostartRemoveFailed)" /SD IDOK
    SetErrorLevel 1
    Abort
  ${EndIf}
skip_autostart:
  ; Keep the removal launcher and Windows registration until the known
  ; payload is gone. Retain the tray helper until the other files are gone.
  !insertmacro DeleteKnownFile "$INSTDIR\vod-core.exe"
  !insertmacro DeleteKnownFile "$INSTDIR\vod-maintenance.exe"
  !insertmacro DeleteKnownFile "$INSTDIR\vod-studio.exe"
  !insertmacro DeleteKnownFile "$INSTDIR\README.txt"
  !insertmacro DeleteKnownFile "$INSTDIR\FFMPEG.txt"
  !insertmacro DeleteKnownFile "$INSTDIR\THIRD-PARTY-NOTICES.txt"
  !insertmacro DeleteKnownFile "$INSTDIR\SBOM.json"
  !insertmacro DeleteKnownFile "$INSTDIR\MANIFEST.json"
  !insertmacro DeleteKnownFile "$INSTDIR\SHA256SUMS.txt"
  ; Never recursively remove a tree which may contain user data from
  ; older custom configurations. Remove the known application entry point.
  !insertmacro DeleteKnownFile "$INSTDIR\web\dist\index.html"
  !insertmacro DeleteKnownFile "$INSTDIR\vod-tray.exe"
  !insertmacro DeleteKnownFile "$SMPROGRAMS\VOD Automation Studio\VOD Automation Studio.lnk"
  !insertmacro RemoveUninstallRegistration
  !insertmacro DeleteKnownFile "$SMPROGRAMS\VOD Automation Studio\Uninstall.lnk"
  !insertmacro DeleteKnownFile "$INSTDIR\uninstall.exe"
  ; Empty-directory cleanup is best effort; retained content is expected.
  RMDir "$SMPROGRAMS\VOD Automation Studio"
  RMDir "$INSTDIR\web\dist\assets"
  RMDir "$INSTDIR\web\dist"
  RMDir "$INSTDIR\web"
  RMDir "$INSTDIR"
  ClearErrors
  ; All data, SQLite files, OAuth blobs, and local media remain untouched.
  !insertmacro ReleaseSetupGuard
SectionEnd
