// Deliberately narrow, dependency-free source contract for the distribution
// jobs. YAML syntax is checked separately. Keep the security-sensitive shell
// steps explicit so a missing, reordered or conditionally bypassed command
// cannot satisfy this contract merely by appearing somewhere in the workflow.
import assert from 'node:assert/strict'
import { readFile } from 'node:fs/promises'
import test from 'node:test'

const workflow = (await readFile(new URL('../.github/workflows/build.yml', import.meta.url), 'utf8')).replace(/\r\n/g, '\n')
const webPackage = JSON.parse(await readFile(new URL('../web/package.json', import.meta.url), 'utf8'))
const windowsBuildScript = (await readFile(new URL('../scripts/Build-Windows.ps1', import.meta.url), 'utf8')).replace(/\r\n/g, '\n')
const linuxBuildScript = (await readFile(new URL('../scripts/build-linux.sh', import.meta.url), 'utf8')).replace(/\r\n/g, '\n')
const webTestCommand = 'cd .. && node --experimental-transform-types --test --test-concurrency=1 "web/tests/*.test.ts" "web/tests/*.test.mjs" web/tests/resource-api-contract.mjs packaging/ci-distribution-contract.test.mjs'
const distributionName = 'Verify distribution boundary and deterministic archive'
const freezeName = 'Freeze independent Linux source before packaging'
const packageName = 'Package server'
const unitSyntaxName = 'Verify packaged service syntax (no service activation)'
const verifyName = 'Verify staged bundle, archive contents and release checksums'
const windowsFreezeName = 'Freeze independent Windows source before packaging'
const windowsPackageName = 'Build installer and portable bundle'
const windowsVerifyName = 'Verify staged bundle, portable ZIP and release checksums'
const distributionCommand = 'node --test --test-concurrency=1 --test-timeout=120000 packaging/linux-delivery.test.mjs packaging/bundle.test.mjs packaging/release-evidence.test.mjs packaging/ci-distribution-contract.test.mjs packaging/sbom.test.mjs'
const windowsDistributionCommand = distributionCommand + ' packaging/windows/installer-localization.test.mjs packaging/windows/installer-lifecycle.test.mjs'

function job(source, name) {
  const rows = source.replace(/\r\n/g, '\n').split('\n')
  const starts = rows.flatMap((row, i) => row === `  ${name}:` ? [i] : [])
  assert.equal(starts.length, 1, `Expected exactly one ${name} job`)
  const start = starts[0]
  const boundary = rows.findIndex((row, i) => i > start && /^(?:  \S|\S)/.test(row))
  const body = rows.slice(start + 1, boundary === -1 ? undefined : boundary)
  const stepsAt = body.indexOf('    steps:')
  assert.ok(stepsAt >= 0, `Missing ${name} steps`)
  assert.equal(body.filter(row => row === '    steps:').length, 1, `Duplicate ${name} steps`)
  assert.ok(!body.slice(0, stepsAt).some(row => /^    (?:if|continue-on-error|defaults):/.test(row)), `${name} job must not bypass distribution gates`)
  const steps = []
  for (const row of body.slice(stepsAt + 1)) {
    if (/^      - \S/.test(row)) steps.push([row.trimStart().slice(2)])
    else if (row.trim()) {
      assert.ok(steps.length > 0 && /^        /.test(row), `Unexpected ${name} step layout`)
      steps.at(-1).push(row.slice(8))
    }
  }
  return steps
}

function named(steps, name) {
  const matches = steps.filter(step => step[0] === 'name: ' + name)
  assert.equal(matches.length, 1, 'Missing or duplicate step: ' + name)
  return matches[0]
}

function literalStep(step, header, commands, label) {
  const split = step.indexOf('run: |')
  assert.ok(split >= 0, label + ' must be an explicit literal shell block')
  assert.deepEqual(step.slice(1, split), header, label + ' must use the expected shell and independent inputs without bypass conditions')
  const actual = step.slice(split + 1).map(line => {
    assert.ok(line.startsWith('  '), label + ' shell indentation')
    return line.slice(2)
  }).filter(line => line.trim() && !line.trimStart().startsWith('#'))
  assert.deepEqual(actual, commands, label + ' commands must be complete, fail-closed and ordered')
}

const freezeCommands = [
  'set -euo pipefail',
  'umask 077',
  'source_status="$(git status --porcelain=v1 --untracked-files=all)"',
  '[[ -z "$source_status" ]]',
  'source_head="$(git rev-parse --verify HEAD)"',
  '[[ "$source_head" =~ ^[a-f0-9]{40}$ ]]',
  'source_dir="$(mktemp -d "$RUNNER_TEMP/vod-linux-source-XXXXXXXX")"',
  'source_freeze="$source_dir/source-before.sha256"',
  'source_sha="$(node packaging/bundle.mjs capture-linux-source "$source_freeze")"',
  '[[ "$source_sha" =~ ^[a-f0-9]{64}$ ]]',
  'node packaging/bundle.mjs check-linux-source "$source_freeze" "$source_sha"',
  '[[ "$(git rev-parse --verify HEAD)" == "$source_head" ]]',
  "printf 'freeze=%s\\nsha256=%s\\nhead=%s\\n' \"$source_freeze\" \"$source_sha\" \"$source_head\" >> \"$GITHUB_OUTPUT\""
]

const verifyHeader = [
  'shell: bash',
  'env:',
  '  VOD_CI_SOURCE_FREEZE: ${{ steps.linux_source.outputs.freeze }}',
  '  VOD_CI_SOURCE_SHA: ${{ steps.linux_source.outputs.sha256 }}',
  '  VOD_CI_SOURCE_HEAD: ${{ steps.linux_source.outputs.head }}'
]
const archiveCheck = 'node scripts/pack-linux.mjs --verify "dist/$name" "dist/$name.tar.gz" "$VOD_CI_SOURCE_SHA"'
const extract = 'tar -xzf "dist/$name.tar.gz" -C "$extracted"'
const unitSyntaxCommands = [
  'set -euo pipefail',
  'unit_dir="$(mktemp -d "$RUNNER_TEMP/vod-unit-XXXXXXXX")"',
  'bundle="$PWD/dist/vod-automation-studio-0.3.2-linux-amd64"',
  'sed "s|/opt/vod-automation/|$bundle/|g" "$bundle/vod-automation.service" > "$unit_dir/vod-automation.service"',
  'sed "s|/opt/vod-automation/|$bundle/|g" "$bundle/vod-automation-backup-template.service" > "$unit_dir/vod-automation-backup@.service"',
  'cp -- "$bundle/vod-automation-backup-template.timer" "$unit_dir/vod-automation-backup@.timer"',
  'systemd-analyze verify "$unit_dir/vod-automation.service" "$unit_dir/vod-automation-backup@.service" "$unit_dir/vod-automation-backup@.timer"'
]
const verifyCommands = [
  'set -euo pipefail',
  '[[ "$VOD_CI_SOURCE_SHA" =~ ^[a-f0-9]{64}$ ]]',
  '[[ "$VOD_CI_SOURCE_HEAD" =~ ^[a-f0-9]{40}$ ]]',
  '[[ "$VOD_CI_SOURCE_FREEZE" == "$RUNNER_TEMP"/vod-linux-source-*/source-before.sha256 ]]',
  'node packaging/bundle.mjs check-linux-source "$VOD_CI_SOURCE_FREEZE" "$VOD_CI_SOURCE_SHA"',
  '[[ "$(git rev-parse --verify HEAD)" == "$VOD_CI_SOURCE_HEAD" ]]',
  'source_status="$(git status --porcelain=v1 --untracked-files=all)"',
  '[[ -z "$source_status" ]]',
  'name=vod-automation-studio-0.3.2-linux-amd64',
  'node packaging/bundle.mjs verify-linux-delivery "dist/$name" 0.3.2 "$VOD_CI_SOURCE_SHA"',
  `node --input-type=module -e 'import {readFileSync} from "node:fs"; const m=JSON.parse(readFileSync(process.argv[1],"utf8")); if(m.webBuild!=="fresh"||m.sourceRevision?.commit!==process.argv[2]||m.sourceRevision?.dirty!==false)process.exit(1)' "dist/$name/MANIFEST.json" "$VOD_CI_SOURCE_HEAD"`,
  '(cd dist && sha256sum -c "$name-SHA256SUMS.txt")',
  archiveCheck,
  'extracted="$(mktemp -d "$RUNNER_TEMP/vod-archive-XXXXXXXX")"',
  extract,
  'node packaging/bundle.mjs verify-linux-delivery "$extracted/$name" 0.3.2 "$VOD_CI_SOURCE_SHA"',
  'cmp -- "dist/$name/MANIFEST.json" "$extracted/$name/MANIFEST.json"',
  'test -x "$extracted/$name/vod-core"',
  'test -x "$extracted/$name/vod-maintenance"',
  'test -x "$extracted/$name/install.sh"',
  'test -x "$extracted/$name/preflight.sh"',
  'test -x "$extracted/$name/uninstall.sh"',
  'test -f "$extracted/$name/vod-automation-backup-template.service"',
  'test -f "$extracted/$name/vod-automation-backup-template.timer"',
  '(cd "$extracted/$name" && sha256sum -c SHA256SUMS.txt)',
  'node scripts/Test-PackagedCore.mjs "$extracted/$name" 0.3.2-dev'
]

const windowsFreezeCommands = [
  "$ErrorActionPreference = 'Stop'",
  '$PSNativeCommandUseErrorActionPreference = $true',
  '$sourceStatus = @(git status --porcelain=v1 --untracked-files=all)',
  "if ($sourceStatus.Count -ne 0) { throw 'Windows source must be clean' }",
  '$sourceHead = git rev-parse --verify HEAD',
  "if ($sourceHead -cnotmatch '^[a-f0-9]{40}$') { throw 'Invalid source HEAD' }",
  "$sourceDir = Join-Path $env:RUNNER_TEMP ('vod-windows-source-' + [Guid]::NewGuid().ToString('N'))",
  'New-Item -ItemType Directory -Path $sourceDir | Out-Null',
  "$sourceFreeze = Join-Path $sourceDir 'source-before.sha256'",
  '$sourceSha = node packaging/ci-windows-delivery.mjs freeze $sourceFreeze',
  "if ($sourceSha -cnotmatch '^[a-f0-9]{64}$') { throw 'Invalid source snapshot hash' }",
  "if ((git rev-parse --verify HEAD) -cne $sourceHead) { throw 'Source HEAD changed' }",
  "if (@(git status --porcelain=v1 --untracked-files=all).Count -ne 0) { throw 'Source changed during freeze' }",
  '@("freeze=$sourceFreeze", "sha256=$sourceSha", "head=$sourceHead") >> $env:GITHUB_OUTPUT'
]
const windowsVerifyHeader = [
  'shell: pwsh',
  'env:',
  '  VOD_CI_SOURCE_FREEZE: ${{ steps.windows_source.outputs.freeze }}',
  '  VOD_CI_SOURCE_SHA: ${{ steps.windows_source.outputs.sha256 }}',
  '  VOD_CI_SOURCE_HEAD: ${{ steps.windows_source.outputs.head }}'
]
const windowsCandidateCheck = 'node packaging/ci-windows-delivery.mjs verify "dist/$name" 0.3.2 $env:VOD_CI_SOURCE_FREEZE $env:VOD_CI_SOURCE_SHA $env:VOD_CI_SOURCE_HEAD'
const windowsVerifyCommands = [
  "$ErrorActionPreference = 'Stop'",
  '$PSNativeCommandUseErrorActionPreference = $true',
  "if ($env:VOD_CI_SOURCE_SHA -cnotmatch '^[a-f0-9]{64}$' -or $env:VOD_CI_SOURCE_HEAD -cnotmatch '^[a-f0-9]{40}$') { throw 'Invalid independent source pin' }",
  "if ((git rev-parse --verify HEAD) -cne $env:VOD_CI_SOURCE_HEAD) { throw 'Source HEAD changed' }",
  "if (@(git status --porcelain=v1 --untracked-files=all).Count -ne 0) { throw 'Source changed after freeze' }",
  "$name = 'vod-automation-studio-0.3.2-windows-amd64'",
  windowsCandidateCheck,
  "if ((git rev-parse --verify HEAD) -cne $env:VOD_CI_SOURCE_HEAD) { throw 'Source HEAD changed during verification' }",
  "if (@(git status --porcelain=v1 --untracked-files=all).Count -ne 0) { throw 'Source changed during verification' }"
]

function assertWindowsContract(windows) {
  const distribution = named(windows, distributionName)
  const freeze = named(windows, windowsFreezeName)
  const pack = named(windows, windowsPackageName)
  const verify = named(windows, windowsVerifyName)
  assert.ok(windows.indexOf(distribution) < windows.indexOf(freeze) &&
    windows.indexOf(freeze) < windows.indexOf(pack) && windows.indexOf(pack) < windows.indexOf(verify),
  'Windows step order: tests, source freeze, package, verify')
  assert.equal(windows.filter(step => step.some(row => row === 'id: windows_source')).length, 1, 'Unique independent Windows source step ID')
  assert.deepEqual(pack.slice(1), ['shell: pwsh', 'run: ./scripts/Build-Windows.ps1'], 'Windows package must not bypass the source gate')
  literalStep(freeze, ['id: windows_source', 'shell: pwsh'], windowsFreezeCommands, 'Independent Windows source freeze')
  literalStep(verify, windowsVerifyHeader, windowsVerifyCommands, 'Windows candidate verification')
  assert.ok(!windows.some(step => step.some(row => /\b(?:Expand-Archive|unzip|bsdtar)\b|\btar\s+[^\n]*(?:--extract|-[A-Za-z]*x[A-Za-z]*\b)/i.test(row))),
    'Windows candidate verification must not extract archives')
  const uploads = windows.filter(step => /^uses: actions\/upload-artifact@/.test(step[0]))
  assert.equal(uploads.length, 1, 'Expected one Windows CI artifact upload')
  assert.ok(windows.indexOf(uploads[0]) > windows.indexOf(verify), 'Windows artifact upload must follow verification')
  assert.deepEqual(uploads[0].slice(1), [
    'with:',
    '  name: windows-amd64',
    '  path: |',
    '    dist/vod-automation-studio-0.3.2-windows-amd64.zip',
    '    dist/vod-automation-studio-0.3.2-windows-amd64-setup.exe',
    '    dist/vod-automation-studio-0.3.2-windows-amd64-SHA256SUMS.txt',
    '  if-no-files-found: error'
  ], 'Windows artifact upload must contain only the verified files and depend on successful verification')
  assert.ok(!windows.some(step => step.some(row => /\b(?:gh\s+release\s+(?:create|upload)|actions\/create-release|softprops\/action-gh-release)\b/.test(row))), 'No Windows release publication')
}

function assertContract(source) {
  const windows = job(source, 'windows')
  const linux = job(source, 'linux')
  assert.deepEqual(named(windows, distributionName).slice(1), ['shell: pwsh', 'run: ' + windowsDistributionCommand], 'Windows distribution suite')
  assertWindowsContract(windows)
  const distribution = named(linux, distributionName)
  const freeze = named(linux, freezeName)
  const pack = named(linux, packageName)
  const unitSyntax = named(linux, unitSyntaxName)
  const verify = named(linux, verifyName)
  assert.deepEqual(distribution.slice(1), ['run: ' + distributionCommand], 'Linux distribution suite')
  assert.deepEqual(pack.slice(1), ['run: bash scripts/build-linux.sh'], 'Linux package must not bypass the source gate')
  assert.ok(linux.indexOf(distribution) < linux.indexOf(freeze) &&
    linux.indexOf(freeze) < linux.indexOf(pack) &&
    linux.indexOf(pack) < linux.indexOf(unitSyntax) &&
    linux.indexOf(unitSyntax) < linux.indexOf(verify), 'Linux step order: tests, source freeze, package, verify')
  assert.equal(linux.filter(step => step.some(row => row === 'id: linux_source')).length, 1, 'Unique independent source step ID')
  literalStep(freeze, ['id: linux_source', 'shell: bash'], freezeCommands, 'Independent source freeze')
  literalStep(unitSyntax, [], unitSyntaxCommands, 'Packaged unit syntax verification')
  literalStep(verify, verifyHeader, verifyCommands, 'Linux archive verification')

  // Recognized extraction/smoke operations must stay in the guarded step.
  // A second extraction step, even if the guarded one is intact, is unsafe.
  for (const step of linux) {
    if (step === verify) continue
    assert.ok(!step.slice(1).some(row => /\b(?:tar|bsdtar)\s+[^\n]*(?:--extract|-[A-Za-z]*x[A-Za-z]*\b)|\b(?:unzip|Expand-Archive)\b|scripts\/Test-PackagedCore\.mjs|scripts\/pack-linux\.mjs\s+--verify\b/.test(row)),
      'Linux extraction, archive verification and packaged Core smoke must stay in the guarded step')
  }
  const uploads = linux.filter(step => /^uses: actions\/upload-artifact@/.test(step[0]))
  assert.equal(uploads.length, 1, 'Expected one existing CI artifact upload')
  assert.ok(linux.indexOf(uploads[0]) > linux.indexOf(verify), 'Artifact upload must follow verification')
  assert.ok(!uploads[0].some(row => /^(?:if|continue-on-error):/.test(row)), 'Artifact upload must depend on successful verification')
  assert.ok(!linux.some(step => step.some(row => /\b(?:gh\s+release\s+(?:create|upload)|actions\/create-release|softprops\/action-gh-release)\b/.test(row))), 'No release publication')
}

function replaceOnce(source, before, after) {
  assert.equal(source.split(before).length, 2, 'Mutation target must occur exactly once: ' + before)
  return source.replace(before, () => after)
}
const commandLine = command => '          ' + command
const stepLine = name => '      - name: ' + name

test('both distribution jobs and independent Linux archive verification satisfy the CI source contract', () => {
  assertContract(workflow)
})

test('optional packaged backup templates are syntax-verified under canonical systemd names without activation', () => {
  for (const command of unitSyntaxCommands.slice(4)) {
    assert.throws(() => assertContract(replaceOnce(workflow, commandLine(command) + '\n', '')), /Packaged unit syntax verification commands/)
  }
  const syntax = commandLine(unitSyntaxCommands.at(-1))
  assert.throws(() => assertContract(replaceOnce(workflow, syntax, syntax + '\n          systemctl enable --now vod-automation-backup@fixture.timer')), /Packaged unit syntax verification commands/)
  for (const command of verifyCommands.filter(command => command.includes('backup-template'))) {
    assert.throws(() => assertContract(replaceOnce(workflow, commandLine(command) + '\n', '')), /Linux archive verification commands/)
  }
})

function assertWebTestContract(pkg, windowsScript, linuxScript) {
  assert.equal(pkg.scripts.test, webTestCommand, 'npm test must select TS, MJS, resource API and CI contracts from the repository root')
  assert.match(windowsScript, /Push-Location \(Join-Path \$root 'web'\)\n\s*try \{\n\s*Invoke-Checked \$npm @\('ci','--no-audit','--no-fund'\)\n\s*Invoke-Checked \$npm @\('run','check'\)\n\s*Invoke-Checked \$npm @\('test'\)\n\s*Invoke-Checked \$npm @\('run','build','--','--emptyOutDir'\)/, 'Windows fresh build must check and test before compiling web assets')
  assert.match(linuxScript, /(?:^|\n)set -euo pipefail\n/)
  assert.match(linuxScript, /\(\n  cd web\n  npm ci --no-audit --no-fund\n  npm run check\n  npm test\n  npm run build -- --emptyOutDir\n\)/, 'Linux fresh build must check and test before compiling web assets')
}

test('standard npm test and both CI fresh packaging paths execute all web unit and contract suites', () => {
  assertWebTestContract(webPackage, windowsBuildScript, linuxBuildScript)
})

test('rejects missing test selection, transformation, repository root or packaging test step', () => {
  for (const required of ['cd .. && ', '--experimental-transform-types ', ' "web/tests/*.test.ts"', ' "web/tests/*.test.mjs"', ' web/tests/resource-api-contract.mjs', ' packaging/ci-distribution-contract.test.mjs']) {
    const changed = { ...webPackage, scripts: { ...webPackage.scripts, test: webTestCommand.replace(required, '') } }
    assert.throws(() => assertWebTestContract(changed, windowsBuildScript, linuxBuildScript), /npm test must select/)
  }
  assert.throws(() => assertWebTestContract(webPackage, windowsBuildScript.replace("Invoke-Checked $npm @('test')", '# omitted'), linuxBuildScript), /Windows fresh build/)
  assert.throws(() => assertWebTestContract(webPackage, windowsBuildScript, linuxBuildScript.replace('  npm test\n', '  npm test || true\n')), /Linux fresh build/)
})

test('rejects packaging before the independently captured source', () => {
  const packageStep = stepLine(packageName) + '\n        run: bash scripts/build-linux.sh\n'
  let changed = replaceOnce(workflow, packageStep, '')
  changed = replaceOnce(changed, stepLine(freezeName), packageStep + stepLine(freezeName))
  assert.throws(() => assertContract(changed), /Linux step order/)
})

test('rejects archive verification moved after extraction or a second unguarded extraction', () => {
  let changed = replaceOnce(workflow, commandLine(archiveCheck) + '\n', '')
  changed = replaceOnce(changed, commandLine(extract), commandLine(extract) + '\n' + commandLine(archiveCheck))
  assert.throws(() => assertContract(changed), /Linux archive verification commands/)
  const earlyExtraction = '      - name: Early extraction\n        run: tar -xzf dist/candidate.tar.gz\n'
  changed = replaceOnce(workflow, stepLine(verifyName), earlyExtraction + stepLine(verifyName))
  assert.throws(() => assertContract(changed), /must stay in the guarded step/)
})

test('rejects a source pin derived from the package or an altered output binding', () => {
  const capture = commandLine(freezeCommands[8])
  const fromPackage = commandLine('source_sha="$(sha256sum dist/candidate/SOURCE-SHA256SUMS.txt)"')
  assert.throws(() => assertContract(replaceOnce(workflow, capture, fromPackage)), /Independent source freeze commands/)
  assert.throws(() => assertContract(replaceOnce(workflow, verifyHeader[3].trim(), 'VOD_CI_SOURCE_SHA: ${{ steps.package.outputs.sha256 }}')), /independent inputs/)
  assert.throws(() => assertContract(replaceOnce(workflow, commandLine(archiveCheck), commandLine(archiveCheck.replace(' "$VOD_CI_SOURCE_SHA"', '')))), /Linux archive verification commands/)
})

test('rejects weakening the private source freeze, clean checkout or HEAD checks', () => {
  for (const command of [freezeCommands[1], freezeCommands[3], freezeCommands[11], verifyCommands[5], verifyCommands[7], verifyCommands[10]]) {
    const line = commandLine(command)
    // The clean status check occurs twice; mutate the first occurrence.
    assert.ok(workflow.includes(line))
    const changed = workflow.replace(line, '          # ' + command)
    assert.throws(() => assertContract(changed), /commands must be complete/)
  }
})

test('rejects conditional or ignored verification failures', () => {
  for (const property of ['        continue-on-error: true\n', '        if: ${{ always() }}\n']) {
    const changed = replaceOnce(workflow, stepLine(verifyName) + '\n', stepLine(verifyName) + '\n' + property)
    assert.throws(() => assertContract(changed), /without bypass conditions/)
  }
  for (const replacement of [archiveCheck + ' || true', '# ' + archiveCheck, 'set +e\n' + commandLine(archiveCheck)]) {
    assert.throws(() => assertContract(replaceOnce(workflow, commandLine(archiveCheck), commandLine(replacement))), /Linux archive verification commands/)
  }
  assert.throws(() => assertContract(replaceOnce(workflow, '  linux:\n', '  linux:\n    continue-on-error: true\n')), /must not bypass/)
})

test('rejects dropping existing checks, extracted source binding or script executability', () => {
  for (const command of [verifyCommands[11], verifyCommands[15], verifyCommands[16], verifyCommands[17], verifyCommands[19], verifyCommands[22], verifyCommands[23]]) {
    assert.throws(() => assertContract(replaceOnce(workflow, commandLine(command) + '\n', '')), /Linux archive verification commands/)
  }
})

test('rejects a weakened distribution suite or unconditional Linux artifact upload', () => {
  const windowsRun = '        shell: pwsh\n        run: ' + windowsDistributionCommand
  assert.throws(() => assertContract(replaceOnce(workflow, windowsRun, '        shell: pwsh\n        run: node --test packaging/bundle.test.mjs')), /Windows distribution suite/)
  const linuxUpload = /(^      - uses: actions\/upload-artifact@[^\n]+\n)(        with:\n          name: linux-amd64)/m
  assert.match(workflow, linuxUpload)
  const changed = workflow.replace(linuxUpload, '$1        if: always()\n$2')
  assert.throws(() => assertContract(changed), /must depend on successful verification/)
})

test('requires SBOM in both jobs and localization/lifecycle only on Windows', () => {
  const windowsRun = '        shell: pwsh\n        run: ' + windowsDistributionCommand
  const linuxRun = stepLine(distributionName) + '\n        run: ' + distributionCommand + '\n'
  for (const file of ['packaging/sbom.test.mjs', 'packaging/windows/installer-localization.test.mjs', 'packaging/windows/installer-lifecycle.test.mjs']) {
    assert.throws(() => assertContract(replaceOnce(workflow, windowsRun, windowsRun.replace(' ' + file, ''))), /Windows distribution suite/)
  }
  assert.throws(() => assertContract(replaceOnce(workflow, linuxRun, linuxRun.replace(' packaging/sbom.test.mjs', ''))), /Linux distribution suite/)
  assert.throws(() => assertContract(replaceOnce(workflow, linuxRun, linuxRun.replace(distributionCommand, windowsDistributionCommand))), /Linux distribution suite/)
})

test('Windows requires independent pre-build source freeze and a clean unchanged checkout', () => {
  const packageStep = stepLine(windowsPackageName) + '\n        shell: pwsh\n        run: ./scripts/Build-Windows.ps1\n'
  let changed = replaceOnce(workflow, packageStep, '')
  changed = replaceOnce(changed, stepLine(windowsFreezeName), packageStep + stepLine(windowsFreezeName))
  assert.throws(() => assertContract(changed), /Windows step order/)
  for (const command of [windowsFreezeCommands[3],windowsFreezeCommands[9],windowsFreezeCommands[12],windowsVerifyCommands[4],windowsVerifyCommands[8]]) {
    assert.throws(() => assertContract(replaceOnce(workflow,commandLine(command),commandLine('# ' + command))), /commands must be complete/)
  }
  assert.throws(() => assertContract(replaceOnce(workflow,windowsVerifyHeader[3].trim(),'VOD_CI_SOURCE_SHA: ${{ steps.package.outputs.sha256 }}')), /independent inputs/)
})

test('Windows rejects extraction, missing archive proof, bypassed verification and wildcard upload', () => {
  const extraction = '      - name: Unsafe extraction\n        shell: pwsh\n        run: Expand-Archive -LiteralPath dist/candidate.zip -DestinationPath out\n'
  assert.throws(() => assertContract(replaceOnce(workflow,stepLine(windowsVerifyName),extraction + stepLine(windowsVerifyName))), /must not extract/)
  assert.throws(() => assertContract(replaceOnce(workflow,commandLine(windowsCandidateCheck),commandLine('node packaging/bundle.mjs verify "dist/$name" windows-amd64 0.3.2'))), /Windows candidate verification commands/)
  assert.throws(() => assertContract(replaceOnce(workflow,stepLine(windowsVerifyName) + '\n',stepLine(windowsVerifyName) + '\n        continue-on-error: true\n')), /without bypass conditions/)
  assert.throws(() => assertContract(replaceOnce(workflow,'            dist/vod-automation-studio-0.3.2-windows-amd64.zip','            dist/*-windows-amd64.zip')), /only the verified files/)
  assert.throws(() => assertContract(replaceOnce(workflow,'        with:\n          name: windows-amd64','        if: always()\n        with:\n          name: windows-amd64')), /depend on successful verification/)
})
