import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import test from 'node:test'

// Offline source-contract tests. The NSIS installer is never executed here.
const source = readFileSync(new URL('./installer.nsi', import.meta.url), 'utf8')
const code = source.split(/\r?\n/).map(line => line.trim())
  .filter(line => line && !line.startsWith(';')).join('\n')

function block(start, end) {
  const from = code.indexOf(start)
  assert.ok(from >= 0, start)
  const to = code.indexOf(end, from + start.length)
  assert.ok(to > from, end)
  return code.slice(from, to)
}

function inOrder(text, ...items) {
  let position = 0
  for (const item of items) {
    const found = text.indexOf(item, position)
    assert.ok(found >= position, `Missing or out of order: ${item}`)
    position = found + item.length
  }
}

const install = block('Section "$(SetupSectionName)" SecStudio', 'SectionEnd')
const uninstall = block('Section "Uninstall"', 'SectionEnd')

test('application-space check uses caller-available 64-bit bytes and aborts on missing/low space', () => {
  const space = block('!macro CheckInstallSpace SECTION', '!macroend')
  inOrder(space, 'SectionGetSize ${SECTION} $2', '${If} $2 <= 0',
    '$(SetupDiskUnknown)', 'SetErrorLevel 1', 'Abort',
    'GetDiskFreeSpaceExW(w "$LOCALAPPDATA", *l.r0, p 0, p 0)',
    '${If} $1 == 0', '$(SetupDiskUnknown)', 'SetErrorLevel 1', 'Abort',
    'System::Int64Op $2 * 1024', 'Pop $2', 'System::Int64Op $0 < $2',
    'Pop $1', '${If} $1 != 0', '$(SetupDiskInsufficient)', 'SetErrorLevel 1', 'Abort')
  assert.doesNotMatch(space, /\bIntOp\b/)
  inOrder(install, '!insertmacro CheckInstallPaths', '!insertmacro CheckInstallSpace ${SecStudio}',
    '--quit', 'install_files:', '!insertmacro AcquireSetupGuard',
    '!insertmacro CheckInstallPaths', '!insertmacro CheckInstallSpace ${SecStudio}',
    'SetOverwrite try', 'SetOutPath "$INSTDIR"')
})

test('every required install mutation has a fresh error flag and immediate abort guard', () => {
  const guard = block('!macro RequireSetupSuccess STEP', '!macroend')
  inOrder(guard, '${If} ${Errors}', 'DetailPrint "$(SetupMutationFailed) ${STEP}"',
    'MessageBox MB_ICONSTOP "$(SetupMutationFailed) ${STEP}" /SD IDOK',
    'SetErrorLevel 1', 'Abort', '${EndIf}')
  const lines = install.split('\n')
  const mutations = []
  for (let i = 0; i < lines.length; i++) {
    if (!/^(SetOutPath|File|WriteUninstaller|CreateDirectory|CreateShortCut|WriteRegStr|WriteRegDWORD)\b/.test(lines[i])) continue
    mutations.push(lines[i])
    assert.equal(lines[i - 1], 'ClearErrors', lines[i])
    assert.match(lines[i + 1], /^!insertmacro RequireSetupSuccess "[^"]+"$/, lines[i])
  }
  assert.equal(mutations.length, 25)
  assert.match(mutations.at(-1), /"DisplayVersion" "\$\{APP_VERSION\}"$/)
  inOrder(install, 'File /r "${BUNDLE}\\web\\dist\\*.*"',
    'WriteUninstaller', 'CreateShortCut', 'WriteRegStr', '"DisplayVersion"',
    '!insertmacro RequireSetupSuccess "$(SetupRegistration)"', '!insertmacro ReleaseSetupGuard')
  assert.doesNotMatch(install, /^SetOverwrite (?:on|off|ifnewer|ifdiff)$/m)
})

test('removal distinguishes missing, failed deletion, and a file that still exists', () => {
  const remove = block('!macro DeleteKnownFile PATH', '!macroend')
  inOrder(remove, '!insertmacro CheckPlainPath "${PATH}"', '${If} $0 != -1',
    'ClearErrors', 'Delete "${PATH}"', '!insertmacro RequireSetupSuccess "${PATH}"',
    '!insertmacro CheckPlainPath "${PATH}"', '${If} $0 != -1',
    'SetErrors', '!insertmacro RequireSetupSuccess "${PATH}"')
  const path = block('!macro CheckPlainPath PATH', '!macroend')
  inOrder(path, 'GetFileAttributesW', '${If} $0 == -1', '${If} $1 != 2', '${AndIf} $1 != 3',
    '$(SetupInspectPath)', 'SetErrorLevel 1', 'Abort')
  assert.doesNotMatch(remove, /Delete\s+\/REBOOTOK/i)
})

test('uninstall registration missing is retryable, access/remaining key aborts', () => {
  const remove = block('!macro RemoveUninstallRegistration', '!macroend')
  assert.equal([...remove.matchAll(/RegOpenKeyExW\(/g)].length, 2)
  inOrder(remove, 'RegOpenKeyExW(', '${If} $1 == 0', 'RegCloseKey', 'ClearErrors',
    'DeleteRegKey HKCU "Software\\Microsoft\\Windows\\CurrentVersion\\Uninstall\\VODAutomationStudio"',
    '!insertmacro RequireSetupSuccess "$(SetupRegistration)"', '${ElseIf} $1 != 2',
    '${AndIf} $1 != 3', 'SetErrors', '!insertmacro RequireSetupSuccess "$(SetupRegistration)"',
    'RegOpenKeyExW(', '${If} $1 == 0', 'RegCloseKey', '${EndIf}',
    '${If} $1 != 2', '${AndIf} $1 != 3', 'SetErrors',
    '!insertmacro RequireSetupSuccess "$(SetupRegistration)"')
})

test('uninstall leaves retry launcher and registration until required payload is removed', () => {
  const removals = [...uninstall.matchAll(/^!insertmacro DeleteKnownFile "([^"]+)"$/gm)]
    .map(match => match[1])
  const payload = [
    'vod-core.exe', 'vod-maintenance.exe', 'vod-studio.exe', 'README.txt', 'FFMPEG.txt',
    'THIRD-PARTY-NOTICES.txt', 'SBOM.json', 'MANIFEST.json', 'SHA256SUMS.txt',
    'web\\dist\\index.html', 'vod-tray.exe',
  ].map(name => '$INSTDIR\\' + name)
  assert.deepEqual(removals, [...payload,
    '$SMPROGRAMS\\VOD Automation Studio\\VOD Automation Studio.lnk',
    '$SMPROGRAMS\\VOD Automation Studio\\Uninstall.lnk', '$INSTDIR\\uninstall.exe'])
  inOrder(uninstall, '--remove-autostart', ...payload.map(name => `!insertmacro DeleteKnownFile "${name}"`),
    '!insertmacro RemoveUninstallRegistration',
    '!insertmacro DeleteKnownFile "$SMPROGRAMS\\VOD Automation Studio\\Uninstall.lnk"',
    '!insertmacro DeleteKnownFile "$INSTDIR\\uninstall.exe"', 'RMDir', 'ClearErrors',
    '!insertmacro ReleaseSetupGuard')
  assert.doesNotMatch(uninstall, /^Delete\b|^DeleteRegKey\b|^RMDir\s+\/r\b|\/REBOOTOK\b/im)
})

test('both lifecycle paths preflight fixed shortcut locations before mutation', () => {
  const shortcut = block('!macro CheckShortcutPaths', '!macroend')
  inOrder(shortcut, '${If} $SMPROGRAMS == ""', 'SetErrors',
    '!insertmacro RequireSetupSuccess "$(SetupShortcuts)"',
    '!insertmacro CheckPlainDirectory "$SMPROGRAMS"',
    '!insertmacro CheckPlainDirectory "$SMPROGRAMS\\VOD Automation Studio"',
    '!insertmacro CheckPlainFile "$SMPROGRAMS\\VOD Automation Studio\\VOD Automation Studio.lnk" 0x80 7',
    '!insertmacro CheckPlainFile "$SMPROGRAMS\\VOD Automation Studio\\Uninstall.lnk" 0x80 7')
  inOrder(install, '!insertmacro CheckShortcutPaths', '--quit', '!insertmacro AcquireSetupGuard',
    '!insertmacro CheckShortcutPaths', 'CreateShortCut')
  inOrder(uninstall, '!insertmacro CheckShortcutPaths', '--quit', '!insertmacro AcquireSetupGuard',
    '!insertmacro CheckShortcutPaths', '!insertmacro DeleteKnownFile')
})

test('upgrade accepts the exact generated admin media worker filename without expanding the static tree allowlist', () => {
  const webTree = block('!macro DefineCheckWebTree PREFIX', '!macroend')
  inOrder(webTree, 'StrCpy $0 $4 6', '${If} $0 == "index-"', 'StrCpy $0 $4 3 -3', '${If} $0 != ".js"', '${If} $0 != ".css"',
    'StrCpy $0 $4 19', 'StrCmpS $0 "admin-media-worker-" 0 admin_worker_invalid', 'StrLen $0 $4', 'IntCmp $0 38 0 admin_worker_invalid admin_worker_invalid',
    'StrCmpS $0 ".js" 0 admin_worker_invalid', 'StrCpy $5 19', 'StrCpy $6 $4 1 $5', 'StrCmpS $6 "0" admin_worker_hex', 'StrCmpS $6 "f" admin_worker_hex admin_worker_invalid',
    'IntOp $5 $5 + 1', '${LoopWhile} $5 < 35', 'Goto admin_worker_valid', 'admin_worker_invalid:', '!insertmacro UnexpectedWebContent', 'admin_worker_valid:',
    '!insertmacro CheckPlainFile "$2\\$4" 0x80 7')
  const accepted = [...webTree.matchAll(/^StrCmpS \$6 "(.)" admin_worker_hex(?: admin_worker_invalid)?$/gm)].map(m => m[1])
  assert.equal(accepted.join(''), '0123456789abcdef')
})
