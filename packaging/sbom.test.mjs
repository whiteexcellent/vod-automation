import assert from 'node:assert/strict'
import { test } from 'node:test'
import { mkdir, mkdtemp, rm, symlink, writeFile } from 'node:fs/promises'
import { join } from 'node:path'
import { fileURLToPath } from 'node:url'
import { inspectNpm } from './sbom.mjs'

const dist = fileURLToPath(new URL('../dist', import.meta.url))
async function scratch(t) {
  await mkdir(dist, { recursive: true })
  const root = await mkdtemp(join(dist, '.sbom-test-'))
  t.after(() => rm(root, { recursive: true, force: true }))
  return root
}
async function install(root, path, data) {
  const dir = join(root, path)
  await mkdir(dir, { recursive: true })
  await writeFile(join(dir, 'package.json'), JSON.stringify(data))
}
const lock = (packages) => ({ lockfileVersion: 3, packages: { '': { name: 'synthetic' }, ...packages } })

test('npm inventory distinguishes installed runtime and build graph from absent optional packages', async t => {
  const root = await scratch(t)
  await install(root, 'node_modules/runtime', { name: 'runtime', version: '1.2.3' })
  await install(root, 'node_modules/@scope/build', { name: '@scope/build', version: '2.0.0', license: 'MIT' })
  const graph = await inspectNpm(root, lock({
    'node_modules/runtime': { version: '1.2.3', license: 'Apache-2.0' },
    'node_modules/@scope/build': { version: '2.0.0', dev: true, license: 'MIT', integrity: 'sha512-YWJjZA==' },
    'node_modules/native-other-os': { version: '3.0.0', dev: true, optional: true }
  }))
  assert.equal(graph.installed.length, 2)
  assert.equal(graph.installed[0].scope, 'build/dev-only')
  assert.equal(graph.installed[0].declaredLicense, 'MIT')
  assert.equal(graph.installed[0].concludedLicense, null)
  assert.equal(graph.installed[0].lockIntegrity, 'sha512-YWJjZA==')
  assert.equal(graph.installed[1].scope, 'runtime-lock-graph')
  assert.equal(graph.installed[1].declaredLicense, null)
  assert.equal(graph.installed[1].lockDeclaredLicense, 'Apache-2.0')
  assert.equal(graph.installed[1].concludedLicense, null)
  assert.equal(graph.absentOptional[0].path, 'node_modules/native-other-os')
})

test('npm inventory fails closed on missing required, corrupt optional, and mismatched package metadata', async t => {
  const root = await scratch(t)
  const path = 'node_modules/pkg'
  await assert.rejects(inspectNpm(root, lock({ [path]: { version: '1.0.0' } })), /ENOENT/)
  await mkdir(join(root, path), { recursive: true })
  await assert.rejects(inspectNpm(root, lock({ [path]: { version: '1.0.0', optional: true } })), /ENOENT/)
  await install(root, path, { name: 'pkg', version: '2.0.0' })
  await assert.rejects(inspectNpm(root, lock({ [path]: { version: '1.0.0' } })), /name\/version differs/)
  await install(root, path, { name: 'different', version: '1.0.0' })
  await assert.rejects(inspectNpm(root, lock({ [path]: { version: '1.0.0' } })), /name\/version differs/)
  await install(root, path, { name: 'pkg', version: '1.0.0', license: 'MIT' })
  await assert.rejects(inspectNpm(root, lock({ [path]: { version: '1.0.0', license: 'Apache-2.0' } })), /license metadata differs/)
  await assert.rejects(inspectNpm(root, lock({ 'node_modules/../pkg': { version: '1.0.0' } })), /Invalid locked dependency/)
  await assert.rejects(inspectNpm(root, lock({ [path]: { version: '1.0.0', link: true } })), /Invalid locked dependency/)
})

test('npm inventory rejects a junction/symlink in a parent even for optional packages', async t => {
  const root = await scratch(t)
  await install(root, 'outside/pkg', { name: '@scope/pkg', version: '1.0.0' })
  await mkdir(join(root, 'node_modules'))
  await symlink(join(root, 'outside'), join(root, 'node_modules', '@scope'), process.platform === 'win32' ? 'junction' : 'dir')
  await assert.rejects(inspectNpm(root, lock({
    'node_modules/@scope/pkg': { version: '1.0.0', optional: true }
  })), /Non-regular installed package path/)
})
