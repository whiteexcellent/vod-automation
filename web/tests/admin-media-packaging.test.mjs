import assert from 'node:assert/strict'
import { mkdir, mkdtemp, readFile, rm, writeFile } from 'node:fs/promises'
import { join } from 'node:path'
import { fileURLToPath } from 'node:url'
import { test } from 'node:test'
import { build } from 'vite'
import { inspectWeb, stageWeb } from '../../packaging/bundle.mjs'

const web = fileURLToPath(new URL('../', import.meta.url))

test('actual Vite worker URL builds a single exact hashed module and survives distribution staging', async t => {
  // Compile only the real worker and a minimal importing entry, never start a
  // browser, network server or the full editor. Keep output isolated from dist.
  const root = await mkdtemp(join(web, '.admin-worker-test-'))
  t.after(() => rm(root, { recursive: true, force: true }))
  await writeFile(join(root, 'index.html'), '<!doctype html><html><body><script type="module" src="/main.ts"></script></body></html>')
  await writeFile(join(root, 'main.ts'), "import workerURL from '../src/admin-media-worker.ts?worker&url'; document.body.textContent = workerURL;")
  const output = join(root, 'output')
  await build({ root, configFile: join(web, 'vite.config.ts'), logLevel: 'silent', build: { outDir: output, emptyOutDir: true } })
  const entries = await inspectWeb(output)
  const workers = entries.filter(name => name.startsWith('assets/admin-media-worker-'))
  assert.equal(workers.length, 1)
  assert.match(workers[0], /^assets\/admin-media-worker-[0-9a-f]{16}\.js$/)
  assert.equal(entries.length, 3, 'only HTML, main module and a single worker module')
  const main = entries.find(name => /^assets\/index-.*\.js$/.test(name))
  assert.ok(main)
  assert.ok((await readFile(join(output, main), 'utf8')).includes('/' + workers[0]))
  const stage = join(root, 'stage')
  await mkdir(stage)
  await stageWeb(output, stage)
  assert.deepEqual(await inspectWeb(join(stage, 'web', 'dist')), entries)
  assert.deepEqual(await readFile(join(stage, 'web', 'dist', workers[0])), await readFile(join(output, workers[0])))
})
