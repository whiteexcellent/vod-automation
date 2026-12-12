// Exercise the extracted server as a normal user, entirely on loopback.
import assert from 'node:assert/strict'
import { spawn } from 'node:child_process'
import { randomUUID } from 'node:crypto'
import { once } from 'node:events'
import { createServer } from 'node:net'
import { mkdtemp, rm } from 'node:fs/promises'
import { tmpdir } from 'node:os'
import { join, resolve } from 'node:path'
import { setTimeout as delay } from 'node:timers/promises'

const [bundleArg, expectedVersion] = process.argv.slice(2)
assert(bundleArg && expectedVersion, 'usage: node Test-PackagedCore.mjs BUNDLE EXPECTED_SOURCE_VERSION')
const bundle = resolve(bundleArg)
const core = join(bundle, process.platform === 'win32' ? 'vod-core.exe' : 'vod-core')
const scratch = await mkdtemp(join(tmpdir(), 'vod-package-'))
const id = randomUUID()
const portProbe = createServer()
await new Promise((resolveListen, rejectListen) => {
  portProbe.once('error', rejectListen)
  portProbe.listen(0, '127.0.0.1', resolveListen)
})
const port = portProbe.address().port
await new Promise((resolveClose, rejectClose) => portProbe.close(error => error ? rejectClose(error) : resolveClose()))
const listen = `127.0.0.1:${port}`
const address = `http://${listen}`

async function checkMissingPolicyRefusal() {
  const child = spawn(core, ['--mode', 'server', '--listen', listen, '--data-dir', join(scratch, 'refused-data'),
    '--web-dir', join(bundle, 'web', 'dist')], { windowsHide: true })
  const closed = once(child, 'close')
  let logs = ''
  for (const stream of [child.stdout, child.stderr]) stream.on('data', data => { logs = (logs + data).slice(-8192) })
  const [code] = await closed
  assert.equal(code, 1, `server mode without auth policy must refuse startup: ${logs}`)
  assert.match(logs, /select exactly one explicit management policy/)
  const probe = createServer()
  await new Promise((resolveListen, rejectListen) => {
    probe.once('error', rejectListen)
    probe.listen(port, '127.0.0.1', resolveListen)
  })
  await new Promise((resolveClose, rejectClose) => probe.close(error => error ? rejectClose(error) : resolveClose()))
}

async function checkRestart(expectPaused) {
  const child = spawn(core, ['--mode', 'pc', '--admin-auth-legacy-local', '--listen', listen, '--data-dir', join(scratch, 'data'),
    '--web-dir', join(bundle, 'web', 'dist'), '--instance-id', id, '--shutdown-stdin'], { windowsHide: true })
  const closed = once(child, 'close')
  // Collect a startup error synchronously with other listeners.
  let startupError
  child.on('error', err => { startupError = err })
  closed.catch(() => {})
  let logs = ''
  for (const stream of [child.stdout, child.stderr]) stream.on('data', data => { logs = (logs + data).slice(-16384) })
  const deadline = Date.now() + 20000
  try {
    while (!logs.includes(address)) {
      if (startupError) throw startupError
      if (child.exitCode !== null || Date.now() >= deadline) throw Error('Core did not start: ' + logs)
      await delay(50)
    }
    const getHealth = async () => {
      const response = await fetch(address + '/api/v1/health', { signal: AbortSignal.timeout(5000) })
      assert.equal(response.status, 200)
      return response.json()
    }
    const health = await getHealth()
    assert.equal(health.version, expectedVersion)
    assert.equal(health.mode, 'pc')
    assert.equal(health.instance_id, id)
    assert.equal(health.paused, expectPaused)
    const index = await fetch(address, { signal: AbortSignal.timeout(5000) })
    assert.equal(index.status, 200)
    assert.match(await index.text(), /<script[^>]+src=/i)
    if (!expectPaused) {
      const paused = await fetch(address + '/api/v1/automation/pause', { method: 'POST',
        headers: { Origin: address, 'X-VOD-Instance-ID': id }, signal: AbortSignal.timeout(5000) })
      assert.equal(paused.status, 200)
      assert.equal((await getHealth()).paused, true)
    }
  } finally {
    child.stdin.end()
    const timeout = setTimeout(() => child.kill('SIGKILL'), 8000)
    try { assert.deepEqual(await closed, [0, null]) } finally { clearTimeout(timeout) }
  }
}

try {
  await checkMissingPolicyRefusal()
  await checkRestart(false)
  await checkRestart(true)
  console.log('PASS packaged Core, web assets, graceful exit and durable pause across restart')
} finally {
  await rm(scratch, { recursive: true, force: true })
}
