import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import test from 'node:test'

const bytes = readFileSync(new URL('./installer.nsi', import.meta.url))
const source = new TextDecoder('utf-8', { fatal: true }).decode(bytes)
const lines = source.split(/\r?\n/)
const code = lines.filter(line => !line.trimStart().startsWith(';')).join('\n')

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
    assert.ok(found >= position, 'Missing or out of order: ' + item)
    position = found + item.length
  }
}

test('NSIS source is explicitly UTF-8 with BOM and both built-in languages', () => {
  // The existing Build-Windows.ps1 invocation has no /INPUTCHARSET option.
  assert.deepEqual([...bytes.subarray(0, 3)], [0xef, 0xbb, 0xbf])
  assert.match(code, /^Unicode true$/m)
  const languages = [...code.matchAll(/^!insertmacro MUI_LANGUAGE "([^"]+)"$/gm)]
    .map(match => match[1])
  assert.deepEqual(languages, ['English', 'Turkish'])
  assert.match(code, /^!define MUI_LANGDLL_ALLLANGUAGES$/m)
})

test('each project-specific language reference resolves in EN and TR', () => {
  const translations = new Map()
  for (const [, name, locale, value] of code.matchAll(
    /^LangString (Setup\w+) \$\{LANG_(ENGLISH|TURKISH)\} "([^"]+)"$/gm
  )) {
    const pair = translations.get(name) ?? {}
    assert.ok(!Object.hasOwn(pair, locale), 'Duplicate: ' + name + ' ' + locale)
    pair[locale] = value
    translations.set(name, pair)
  }
  const referenced = new Set([...code.matchAll(/\$\((Setup\w+)\)/g)].map(m => m[1]))
  assert.ok(referenced.size >= 25)
  assert.deepEqual([...translations.keys()].sort(), [...referenced].sort())
  for (const name of referenced) {
    const pair = translations.get(name)
    assert.deepEqual(Object.keys(pair).sort(), ['ENGLISH', 'TURKISH'], name)
    assert.ok(pair.ENGLISH.trim() && pair.TURKISH.trim(), name)
    if (name !== 'SetupSectionName') {
      assert.notEqual(pair.ENGLISH, pair.TURKISH, name)
    }
  }
  // A valid Turkish sentence can consist entirely of ASCII letters.
  // Verify Unicode across the catalogue and key user-facing strings instead.
  const turkish = [...translations.values()].map(pair => pair.TURKISH).join(' ')
  for (const letter of 'çğıöşü') assert.ok(turkish.includes(letter), letter)
  assert.match(translations.get('SetupWelcome').TURKISH, /kullanıcınız/)
  assert.match(translations.get('SetupLaunch').TURKISH, /şimdi aç/)
})

test('custom stop messages use the selected locale and retain diagnostic paths', () => {
  const messages = lines.filter(line => /^\s*MessageBox\b/.test(line))
  assert.ok(messages.length >= 17)
  for (const message of messages) {
    assert.match(message, /^\s*MessageBox MB_ICONSTOP "\$\(Setup\w+\)(?: [^"]+)?"(?: \/SD IDOK)?$/)
  }
  for (const name of [
    'SetupExpectedDirectory', 'SetupFileLocked', 'SetupFileIdentity',
    'SetupAliasedFile', 'SetupInspectPath', 'SetupIndirectPath'
  ]) {
    assert.ok(code.includes('MessageBox MB_ICONSTOP "$(' + name + ') ${PATH}"'))
  }
  assert.ok(code.includes('MessageBox MB_ICONSTOP "$(SetupInspectWeb) $2"'))
})

test('language selection precedes both entrypoint checks without persisting settings', () => {
  const init = block('Function .onInit', 'FunctionEnd')
  inOrder(init, '!insertmacro MUI_LANGDLL_DISPLAY', '${RunningX64}',
    'StrCpy $INSTDIR "$LOCALAPPDATA\\Programs\\VOD Automation Studio"')
  const uninit = block('Function un.onInit', 'FunctionEnd')
  inOrder(uninit, 'SetShellVarContext current', '!insertmacro MUI_UNGETLANGUAGE',
    'StrCmp $INSTDIR "$LOCALAPPDATA\\Programs\\VOD Automation Studio"')
  assert.doesNotMatch(code, /MUI_LANGDLL_REGISTRY_|MUI_LANGDLL_SAVELANGUAGE/)
})

test('review paths are read-only and optional launch stays unchecked', () => {
  const review = block('Function SetupReview', 'FunctionEnd')
  inOrder(code, '!insertmacro MUI_PAGE_WELCOME', 'Page custom SetupReview',
    '!insertmacro MUI_PAGE_INSTFILES')
  inOrder(review, '${NSD_CreateText} 0u 10u 100% 13u "$INSTDIR"',
    'SendMessage $0 ${EM_SETREADONLY} 1 0',
    '${NSD_CreateText} 0u 37u 100% 13u "$LOCALAPPDATA\\VODAutomationStudio\\data"',
    'SendMessage $0 ${EM_SETREADONLY} 1 0')
  assert.doesNotMatch(review, /\b(NSD_GetText|StrCpy \$INSTDIR|Exec(?:Wait|Shell)?|WriteReg\w*|CreateDirectory|SetOutPath)\b/)
  assert.match(code, /^RequestExecutionLevel user$/m)
  assert.doesNotMatch(code, /MUI_PAGE_DIRECTORY|MUI_PAGE_COMPONENTS|MUI_FINISHPAGE_RUN_FUNCTION/)
  inOrder(code, '!define MUI_FINISHPAGE_RUN "$INSTDIR\\vod-tray.exe"',
    '!define MUI_FINISHPAGE_RUN_NOTCHECKED', '!insertmacro MUI_PAGE_FINISH')
  assert.match(code, /^!define MUI_UNCONFIRMPAGE_TEXT_TOP "\$\(SetupUninstallConfirm\)"$/m)
})

test('upgrade and uninstall keep existing safety fences and scoped writes', () => {
  const install = block('Section "$(SetupSectionName)" SecStudio', 'SectionEnd')
  inOrder(install, '!insertmacro CheckInstallPaths', '--quit', 'install_files:',
    '!insertmacro AcquireSetupGuard', '!insertmacro CheckInstallPaths',
    '!insertmacro CheckIdleBinaries', '!insertmacro CheckWebTree ""',
    'SetOverwrite try', 'SetOutPath "$INSTDIR"', 'File "${BUNDLE}\\vod-core.exe"',
    'WriteUninstaller', '!insertmacro ReleaseSetupGuard')
  const uninstall = block('Section "Uninstall"', 'SectionEnd')
  inOrder(uninstall, '!insertmacro CheckInstallPaths', '--quit', 'remove_files:',
    '!insertmacro AcquireSetupGuard', '!insertmacro CheckInstallPaths',
    '!insertmacro CheckIdleBinaries', '!insertmacro CheckWebTree "un."',
    '--remove-autostart', 'skip_autostart:',
    '!insertmacro DeleteKnownFile "$INSTDIR\\web\\dist\\index.html"',
    '!insertmacro DeleteKnownFile "$SMPROGRAMS', '!insertmacro ReleaseSetupGuard')
  assert.doesNotMatch(code, /^\s*RMDir\s+\/r\b/im)
  for (const line of [...install.split('\n'), ...uninstall.split('\n')]) {
    if (/^\s*(?:Delete|RMDir|SetOutPath|CreateDirectory|!insertmacro DeleteKnownFile)\b/.test(line)) {
      assert.match(line, /"\$(?:INSTDIR|SMPROGRAMS)(?:\\|")/)
    }
    if (/^\s*(?:WriteReg\w+|DeleteRegKey)\b/.test(line)) {
      assert.match(line, /\bHKCU "Software\\Microsoft\\Windows\\CurrentVersion\\Uninstall\\VODAutomationStudio"/)
    }
  }
  const executed = [...code.matchAll(/^\s*ExecWait (.+)$/gm)].map(m => m[1])
  assert.deepEqual(executed, [
    '\'"$INSTDIR\\vod-tray.exe" --quit\' $0',
    '\'"$INSTDIR\\vod-tray.exe" --quit\' $0',
    '\'"$INSTDIR\\vod-tray.exe" --remove-autostart\' $0'
  ])
  assert.doesNotMatch(code, /\b(?:ExecShell|NSISdl::|inetc::|nsExec::|RequestExecutionLevel admin)\b/)
})
