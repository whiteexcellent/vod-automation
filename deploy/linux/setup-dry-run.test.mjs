// Tests only inert bundle files and temporary fixture roots. Never execute
// native apply, systemctl, sudo, useradd/groupadd, or package executables.
import assert from 'node:assert/strict'
import { createHash } from 'node:crypto'
import { spawnSync } from 'node:child_process'
import { cp, link, mkdir, mkdtemp, readFile, readdir, rm, stat, symlink, writeFile } from 'node:fs/promises'
import { join, resolve } from 'node:path'
import { fileURLToPath } from 'node:url'
import test from 'node:test'

const repo = fileURLToPath(new URL('../../', import.meta.url))
const build = join(repo, 'build')
const scripts = ['preflight.sh', 'install.sh', 'uninstall.sh']
const bash = process.env.VOD_TEST_BASH || (process.platform === 'win32'
  ? 'C:\\Program Files\\Git\\bin\\bash.exe' : '/bin/bash')
const hash = data => createHash('sha256').update(data).digest('hex')
const posix = path => process.platform === 'win32'
  ? path.replace(/^([A-Za-z]):[\\/]/, (_, drive) => '/' + drive.toLowerCase() + '/').replaceAll('\\', '/')
  : path
const unitName = 'vod-automation.service'
const account = 'vod-automation'
const media = 'INERT PRIVATE MEDIA FIXTURE'
const credential = 'INERT PRIVATE CONFIG FIXTURE - NEVER PRINT'
const depPaths = [
  'usr/bin/systemctl', 'usr/bin/systemd-analyze', 'usr/bin/getent', 'usr/bin/flock',
  'usr/sbin/useradd', 'usr/sbin/groupadd', 'usr/sbin/nologin', 'usr/bin/passwd',
  'usr/bin/ffmpeg', 'usr/bin/ffprobe'
]

function run(script, args) {
  const env = Object.fromEntries(Object.entries(process.env).filter(([key]) =>
    !/^(?:BASH_ENV|ENV|CDPATH|SHELLOPTS|BASHOPTS)$/i.test(key)))
  const result = spawnSync(bash, ['--noprofile','--norc', 'deploy/linux/' + script, ...args], {
    cwd: repo, windowsHide: true, encoding: 'utf8', timeout: 30000, maxBuffer: 512 * 1024, env
  })
  assert.ifError(result.error)
  assert.notEqual(result.status, null, result.signal ?? '')
  return { code: result.status, out: result.stdout.replaceAll('\r\n','\n'), err: result.stderr.replaceAll('\r\n','\n') }
}

async function put(path, data) {
  await mkdir(resolve(path, '..'), { recursive: true })
  await writeFile(path, data)
}

async function fixture(t) {
  await mkdir(build, { recursive: true })
  const home = await mkdtemp(join(build, 'linux-setup-dry-run-'))
  t.after(() => rm(home, { recursive: true, force: true }))
  const root = join(home, 'fixture-root')
  const bundle = join(home, 'reviewed-bundle')
  for (const path of ['opt', 'etc/systemd/system', 'var/lib', 'run/systemd/system',
    'usr/lib/systemd/system','usr/bin','usr/sbin'])
    await mkdir(join(root, path), { recursive: true })
  for (const path of depPaths)
    await put(join(root,path), '#!/bin/bash\nexit 99 # inert; must never execute\n')
  await put(join(root,'etc/passwd'), '')
  await put(join(root,'etc/group'), '')
  const files = {
    'vod-core': 'INERT NOT AN ELF',
    'vod-maintenance': 'INERT NOT AN ELF',
    'README.md': 'synthetic documentation',
    'FFMPEG.txt': 'synthetic external notice',
    'THIRD-PARTY-NOTICES.txt': 'synthetic license notice',
    'SBOM.json': '{"synthetic":true}',
    'MANIFEST.json': '{"synthetic":true}',
    'web/dist/index.html': '<script src="/assets/index-Abc123.js"></script>',
    'web/dist/assets/index-Abc123.js': 'export const synthetic = 1;',
    [unitName]: await readFile(join(repo,'deploy',unitName))
  }
  for (const [path, data] of Object.entries(files)) await put(join(bundle,path),data)
  const sums = Object.keys(files).sort().map(path => hash(files[path]) + '  ' + path).join('\n') + '\n'
  await put(join(bundle,'SHA256SUMS.txt'),sums)
  const f = {
    home, root, bundle, sums, files, pin: hash(sums),
    app: join(root,'opt',account), service: join(root,'etc/systemd/system',unitName),
    data: join(root,'var/lib',account), config: join(root,'etc',account),
    args(script, extra = []) {
      return ['--dry-run','--root',posix(root),
        ...(script === 'uninstall.sh' ? [] : ['--bundle',posix(bundle)]),
        '--sums-sha256',f.pin,...extra]
    },
    call(script, extra = []) { return run(script,f.args(script,extra)) },
    async replaceSums(sums) {
      await writeFile(join(bundle,'SHA256SUMS.txt'),sums)
      f.pin = hash(sums)
    },
    async changeBundleFile(path, contents) {
      await writeFile(join(bundle,path),contents)
      const current = await readFile(join(bundle,'SHA256SUMS.txt'),'utf8')
      const changed = current.split('\n').map(row => row.slice(66) === path
        ? hash(contents) + '  ' + path : row).join('\n')
      await f.replaceSums(changed)
    },
    async existingData() {
      await writeFile(join(root,'etc/passwd'),'vod-automation:x:997:997::/var/lib/vod-automation:/usr/sbin/nologin\n')
      await writeFile(join(root,'etc/group'),'vod-automation:x:997:\n')
      await put(join(f.data,'core.lock'),'')
      await put(join(f.data,'studio.sqlite'),'INERT DATABASE FIXTURE')
      await put(join(f.data,'media','original.mp4'),media)
      await put(join(f.config,'private.conf'),credential)
    },
    async installed() {
      await f.existingData()
      await cp(bundle,f.app,{ recursive: true, force: false, errorOnExist: true })
      await put(join(f.app,'.vod-install-owner'),'vod-linux-setup-v1\nsums_sha256=' + f.pin + '\n')
      await put(f.service,await readFile(join(bundle,unitName)))
    }
  }
  return f
}

// Snapshot only the test-owned tree, without following links or inspecting
// any actual host files. Compare path inventory and bytes, not atime.
async function snapshot(root) {
  const result = {}
  async function walk(dir, prefix = '') {
    for (const entry of (await readdir(dir,{ withFileTypes: true })).sort((a,b) => a.name.localeCompare(b.name))) {
      const path = join(dir,entry.name), rel = prefix + entry.name
      if (entry.isSymbolicLink()) result[rel] = 'link'
      else if (entry.isDirectory()) {
        result[rel] = 'dir'
        await walk(path,rel + '/')
      } else {
        assert.ok(entry.isFile())
        result[rel] = hash(await readFile(path))
      }
    }
  }
  await walk(root)
  return result
}

async function unchanged(f, call, expectedCode, pattern) {
  const before = await snapshot(f.home)
  const result = call()
  assert.equal(result.code,expectedCode, result.out + '\n' + result.err)
  assert.match(result.out + result.err,pattern)
  assert.doesNotMatch(result.out + result.err,/INERT PRIVATE CONFIG FIXTURE|INERT PRIVATE MEDIA FIXTURE/)
  assert.deepEqual(await snapshot(f.home),before)
  return result
}

test('all three scripts parse with the installed Bash', () => {
  for (const name of scripts) {
    const result = spawnSync(bash,['--noprofile','--norc','-n','deploy/linux/' + name],{
      cwd:repo, windowsHide:true, encoding:'utf8', timeout:10000
    })
    assert.ifError(result.error)
    assert.equal(result.status,0,result.stderr)
  }
})

test('read-only preflight is deterministic and verifies the real shipped service contract', async t => {
  const f = await fixture(t)
  const a = await unchanged(f,()=>f.call('preflight.sh'),0,/PASS read-only preflight/)
  const b = await unchanged(f,()=>f.call('preflight.sh'),0,/PASS read-only preflight/)
  assert.equal(a.out,b.out)
  assert.match(a.out,/installed=0; existing-data=0/)
  assert.match(a.out,/no automatic start, enable, public bind or credential generation/)
})

test('fresh install and absent uninstall are dry-run plans only', async t => {
  const f = await fixture(t)
  await unchanged(f,()=>f.call('install.sh'),0,/stage and verify files, publish disabled unit/)
  await unchanged(f,()=>f.call('uninstall.sh'),0,/no installed application or unit; no-op/)
})

test('existing private state/media/account and installed app are retained byte-for-byte in dry-run', async t => {
  const f = await fixture(t)
  await f.installed()
  const install = await unchanged(f,()=>f.call('install.sh'),0,/identical owned installation; no-op/)
  assert.match(install.out,/existing-data=1/)
  assert.match(install.out,/verified independent backup and restore review required/)
  await unchanged(f,()=>f.call('uninstall.sh'),0,/quarantine exact owned application\/unit/)
  assert.equal(await readFile(join(f.data,'media/original.mp4'),'utf8'),media)
  assert.equal(await readFile(join(f.config,'private.conf'),'utf8'),credential)
})

test('retained state without an application requires backup review, never migration or rewrite', async t => {
  const f = await fixture(t)
  await f.existingData()
  await unchanged(f,()=>f.call('install.sh'),0,/installed=0; existing-data=1/)
  await unchanged(f,()=>f.call('uninstall.sh'),0,/no installed application or unit; no-op/)
})

test('configuration-only retained state still requires backup and restore review', async t => {
  const f = await fixture(t)
  await put(join(f.config,'private.conf'),credential)
  const install = await unchanged(f,()=>f.call('install.sh'),0,/existing-data=0; existing-config=1/)
  assert.match(install.out,/verified independent backup and restore review required/)
  const uninstall = await unchanged(f,()=>f.call('uninstall.sh'),0,/existing-data=0; existing-config=1/)
  assert.match(uninstall.out,/verified independent backup and restore review required/)
})

test('missing required native dependency and optional media readiness are explicit', async t => {
  const f = await fixture(t)
  await rm(join(f.root,'usr/bin/systemctl'))
  await unchanged(f,()=>f.call('preflight.sh'),1,/Missing fixture dependency: usr\/bin\/systemctl/)
  await put(join(f.root,'usr/bin/systemctl'),'inert')
  await rm(join(f.root,'usr/bin/ffprobe'))
  const result = await unchanged(f,()=>f.call('install.sh'),0,/fixture media tools missing/)
  assert.match(result.out,/PASS dry-run/)
  await unchanged(f,()=>f.call('preflight.sh',['--require-media']),1,/FFmpeg and FFprobe are required/)
})

test('wrong independent checksum pin, same-size binary mutation and absent SBOM fail closed', async t => {
  const f = await fixture(t)
  const pin = f.pin
  f.pin = 'a'.repeat(64)
  await unchanged(f,()=>f.call('preflight.sh'),1,/checksum-list pin mismatch/)
  f.pin = pin
  const original = f.files['vod-core']
  await writeFile(join(f.bundle,'vod-core'),'X'.repeat(original.length))
  await unchanged(f,()=>f.call('install.sh'),1,/payload hash mismatch/)
  await writeFile(join(f.bundle,'vod-core'),original)
  await rm(join(f.bundle,'SBOM.json'))
  await unchanged(f,()=>f.call('install.sh'),1,/Missing, linked or non-regular file/)
})

test('unexpected files, duplicate and traversal checksum records cannot be repinned into a valid bundle', async t => {
  const f = await fixture(t)
  await put(join(f.bundle,'extra.txt'),'unknown')
  await unchanged(f,()=>f.call('install.sh'),1,/Unexpected bundle entry/)
  await rm(join(f.bundle,'extra.txt'))
  const first = f.sums.split('\n')[0]
  await f.replaceSums(f.sums + first + '\n')
  await unchanged(f,()=>f.call('preflight.sh'),1,/Missing, extra or duplicate checksum path/)
  await f.replaceSums(f.sums + 'a'.repeat(64) + '  ../outside\n')
  await unchanged(f,()=>f.call('preflight.sh'),1,/Missing, extra or duplicate checksum path/)
})

test('repinned public bind, root user and extra execution directives are refused', async t => {
  const f = await fixture(t)
  const original = f.files[unitName].toString('utf8')
  for (const unit of [
    original.replace('127.0.0.1:18765','0.0.0.0:18765'),
    original.replace('User=vod-automation','User=root'),
    original.replace('Restart=on-failure','ExecStartPost=/bin/true\nRestart=on-failure')
  ]) {
    await f.changeBundleFile(unitName,unit)
    await unchanged(f,()=>f.call('install.sh'),1,/differs from the reviewed loopback-only unit/)
  }
})

test('fixture root aliases, protected-path overlap and noncanonical roots are refused', async t => {
  const f = await fixture(t)
  const alias = join(f.home,'root-alias')
  await symlink(f.root,alias,process.platform === 'win32' ? 'junction' : 'dir')
  const args = f.args('install.sh')
  args[2] = posix(alias)
  await unchanged(f,()=>run('install.sh',args),1,/canonical directory/)
  args[2] = posix(f.root) + '/../fixture-root'
  await unchanged(f,()=>run('install.sh',args),1,/canonical directory/)
  const nested = join(f.root,'nested-bundle')
  await cp(f.bundle,nested,{recursive:true})
  const nestedArgs = f.args('install.sh')
  nestedArgs[4] = posix(nested)
  await unchanged(f,()=>run('install.sh',nestedArgs),1,/overlaps fixture root/)
})

test('linked data directory, linked bundle tree and hard-linked payload are rejected', async t => {
  const f = await fixture(t)
  await f.existingData()
  await rm(f.data,{recursive:true})
  const outside = join(f.home,'outside-data')
  await put(join(outside,'original.mp4'),media)
  await symlink(outside,f.data,process.platform === 'win32' ? 'junction' : 'dir')
  await unchanged(f,()=>f.call('install.sh'),1,/private directory is not a plain canonical directory/i)
  await rm(f.data,{recursive:true})
  const assets = join(f.bundle,'web/dist/assets')
  const external = join(f.home,'outside-assets')
  await cp(assets,external,{recursive:true})
  await rm(assets,{recursive:true})
  await symlink(external,assets,process.platform === 'win32' ? 'junction' : 'dir')
  await unchanged(f,()=>f.call('install.sh'),1,/Noncanonical or linked directory/)
  await rm(assets,{recursive:true})
  await cp(external,assets,{recursive:true})
  const outsideBinary = join(f.home,'outside-binary')
  await writeFile(outsideBinary,f.files['vod-core'])
  await rm(join(f.bundle,'vod-core'))
  await link(outsideBinary,join(f.bundle,'vod-core'))
  assert.ok((await stat(outsideBinary)).nlink > 1)
  await unchanged(f,()=>f.call('install.sh'),1,/Hard-linked file refused/)
})

test('partial install and failed-install residue are preserved for review', async t => {
  const f = await fixture(t)
  await f.existingData()
  await put(join(f.app,'vod-core'),'interrupted partial copy')
  await unchanged(f,()=>f.call('install.sh'),1,/Partial install/)
  await unchanged(f,()=>f.call('uninstall.sh'),1,/Partial install/)
  await rm(f.app,{recursive:true})
  await put(join(f.root,'opt/.vod-automation-stage.interrupted','partial'),'failed staging bytes')
  await unchanged(f,()=>f.call('install.sh'),1,/Incomplete setup\/removal evidence/)
  await unchanged(f,()=>f.call('uninstall.sh'),1,/Incomplete setup\/removal evidence/)
})

test('uninstall refuses unknown ownership and changed app/unit, preserving all data', async t => {
  const f = await fixture(t)
  await f.installed()
  await writeFile(join(f.app,'.vod-install-owner'),'unknown marker')
  await unchanged(f,()=>f.call('uninstall.sh'),1,/Unknown installed ownership marker/)
  await writeFile(join(f.app,'.vod-install-owner'),'vod-linux-setup-v1\nsums_sha256=' + f.pin + '\n')
  await writeFile(f.service,'unknown unit')
  await unchanged(f,()=>f.call('uninstall.sh'),1,/Installed unit differs/)
  await writeFile(f.service,f.files[unitName])
  await writeFile(join(f.app,'README.md'),'unknown modification')
  await unchanged(f,()=>f.call('uninstall.sh'),1,/payload hash mismatch/)
})

test('unit drop-ins, alternate units and enabled entries fail closed', async t => {
  const f = await fixture(t)
  await f.installed()
  const dropin = join(f.root,'etc/systemd/system',unitName + '.d')
  await put(join(dropin,'override.conf'),'[Service]\nUser=root\n')
  await unchanged(f,()=>f.call('install.sh'),1,/Unit drop-in requires independent review/)
  await rm(dropin,{recursive:true})
  const alternate = join(f.root,'usr/lib/systemd/system',unitName)
  await put(alternate,'unknown')
  await unchanged(f,()=>f.call('uninstall.sh'),1,/Conflicting alternate unit/)
  await rm(alternate)
  await put(join(f.root,'etc/systemd/system/multi-user.target.wants',unitName),'enabled marker')
  await unchanged(f,()=>f.call('uninstall.sh'),1,/Service must be disabled/)
})

test('existing data without dedicated account, unsafe shell or missing Core lock is refused', async t => {
  const f = await fixture(t)
  await put(join(f.data,'studio.sqlite'),'inert')
  await unchanged(f,()=>f.call('install.sh'),1,/Existing data has no verified dedicated account/)
  await f.existingData()
  await writeFile(join(f.root,'etc/passwd'),'vod-automation:x:997:997::/var/lib/vod-automation:/bin/bash\n')
  await unchanged(f,()=>f.call('install.sh'),1,/not the dedicated non-login system user/)
  await f.existingData()
  await writeFile(join(f.root,'etc/group'),'vod-automation:x:997:other-user\n')
  await unchanged(f,()=>f.call('uninstall.sh'),1,/Unsafe existing service group/)
  await f.existingData()
  await rm(join(f.data,'core.lock'))
  await unchanged(f,()=>f.call('install.sh'),1,/Nonempty existing data lacks the expected Core lock/)
})

test('shared UID, primary GID, group alias and supplementary membership are refused', async t => {
  const f = await fixture(t)
  await f.existingData()
  const passwd = join(f.root,'etc/passwd'), group = join(f.root,'etc/group')
  const originalPasswd = await readFile(passwd,'utf8'), originalGroup = await readFile(group,'utf8')
  await writeFile(passwd,originalPasswd + 'other:x:997:996::/nonexistent:/usr/sbin/nologin\n')
  await unchanged(f,()=>f.call('install.sh'),1,/Service UID is shared/)
  await writeFile(passwd,originalPasswd + 'other:x:996:997::/nonexistent:/usr/sbin/nologin\n')
  await unchanged(f,()=>f.call('uninstall.sh'),1,/Service primary GID is shared/)
  await writeFile(passwd,originalPasswd)
  await writeFile(group,originalGroup + 'other:x:997:\n')
  await unchanged(f,()=>f.call('install.sh'),1,/Service GID has another local group alias/)
  await writeFile(group,originalGroup + 'other:x:996:vod-automation\n')
  await unchanged(f,()=>f.call('uninstall.sh'),1,/Service account has another local supplementary group/)
})

test('dry-run cannot request apply-only confirmation or conflicting modes', async t => {
  const f = await fixture(t)
  await unchanged(f,()=>f.call('install.sh',['--confirm-install']),1,/Confirmation flags are apply-only/)
  await unchanged(f,()=>f.call('install.sh',['--dry-run']),1,/Choose exactly one mode/)
  await unchanged(f,()=>f.call('uninstall.sh',['--backup-reviewed']),1,/Confirmation flags are apply-only/)
})

test('static apply contract gates mutations and rollback preserves private state', async () => {
  const pre = await readFile(join(repo,'deploy/linux/preflight.sh'),'utf8')
  const install = await readFile(join(repo,'deploy/linux/install.sh'),'utf8')
  const uninstall = await readFile(join(repo,'deploy/linux/uninstall.sh'),'utf8')
  for (const text of [install,uninstall]) {
    assert.ok(text.indexOf('exit 0') < text.indexOf('Native apply gate denied.'))
    assert.ok(text.indexOf('Native apply gate denied.') < text.indexOf('acquire_setup_lock'))
    assert.ok(text.indexOf('acquire_setup_lock') < text.indexOf('acquire_existing_data_lock'))
    assert.match(text,/trap rollback_\w+ EXIT/)
    assert.match(text,/trap 'exit 130' INT/)
    assert.match(text,/mv -T --no-clobber/)
    assert.doesNotMatch(text,/\b(?:sudo|userdel|groupdel)\s/)
    assert.doesNotMatch(text,/\bsystemctl\s+(?:--system\s+)?(?:start|enable|restart|stop|disable)\b/)
    assert.doesNotMatch(text,/\brm\s+-[a-z]*r[a-z]*\b|\bchown\s+-[a-z]*R[a-z]*\b/)
    assert.doesNotMatch(text,/\b(?:curl|wget|apt-get|openssl)\s/)
    assert.doesNotMatch(text,/generate-credential-key/)
  }
  assert.match(pre,/root=\/\s+export PATH=\/usr\/sbin:\/usr\/bin:\/sbin:\/bin/)
  assert.match(pre,/StateDirectoryMode=0700/)
  assert.match(pre,/NoNewPrivileges=yes/)
  assert.match(install,/useradd --system --gid "\$ACCOUNT"/)
  assert.match(install,/mkdir -m 0700 -- "\$config"/)
  assert.match(install,/mkdir -m 0700 -- "\$data"/)
  assert.match(install,/systemd-analyze --system verify/)
  assert.match(uninstall,/REMOVE-APP-RETAIN-ALL-DATA/)
  assert.match(uninstall,/VERIFIED-BACKUP-AND-RESTORE-REVIEW/)
  assert.match(uninstall,/rm -- "\$app_quarantine\/app\/\$name"/)
  assert.doesNotMatch(uninstall,/\brm\s+[^\n]*"\$(?:data|config)\b/)
})
