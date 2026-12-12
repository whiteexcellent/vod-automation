import test from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { compile } from 'svelte/compiler'
import { render } from 'svelte/server'

// Compile the actual component; use the SSR module only to exercise its
// exported policy functions and prove rendering has no network side effects.
// No browser, running Core, real account or new dependency is needed.
const source = readFileSync(new URL('../src/KickSubscriptionPanel.svelte', import.meta.url), 'utf8')
const compiled = compile(source, {generate: 'server', filename: 'KickSubscriptionPanel.svelte'})
const componentURL = new URL('../src/KickSubscriptionPanel.svelte', import.meta.url)
const resolveSpecifier = (specifier: string) => {
  if (!specifier.startsWith('.')) return import.meta.resolve(specifier)
  const resolved = new URL(/\.[a-z0-9]+$/i.test(specifier) ? specifier : specifier + '.ts', componentURL)
  return resolved.href
}
const code = compiled.js.code.replace(/from '([^']+)'/g, (_, specifier) => 'from ' + JSON.stringify(resolveSpecifier(specifier)))
const panel = await import('data:text/javascript;base64,' + Buffer.from(code).toString('base64'))
const target = {id: 'a'.repeat(32), broadcaster_id: '9007199254740993', event: 'chat.message.sent'}
const local = {
  channel_id: target.id, app_id: 'app-fixture', broadcaster_id: target.broadcaster_id,
  event: target.event, version: 1, state: 'unmanaged', revision: 0, updated_at: '0001-01-01T00:00:00Z'
}
function observation(state = 'unmanaged', observed = 'missing', ids: string[] = [], subscription_id?: string) {
  return {local: {...local, state, revision: state === 'unmanaged' ? 0 : 3,
    ...(subscription_id ? {subscription_id} : {})}, observed, matching_ids: ids}
}

test('Kick subscription panel renders without issuing requests', () => {
  const original = globalThis.fetch
  globalThis.fetch = async () => { throw new Error('Unexpected fetch during render') }
  try {
    const channel = {id: target.id, platform: 'kick', slug: 'fixture', created_at: '', broadcaster_id: target.broadcaster_id}
    const enabled = render(panel.default, {props: {channels: [channel], enabled: true, lang: 'en'}}).body
    assert.match(enabled, /Inspect subscriptions \(read-only\)/)
    assert.match(enabled, /9007199254740993/)
    assert.doesNotMatch(enabled, /Create subscription/)
    const disabled = render(panel.default, {props: {channels: [channel], enabled: false, lang: 'tr'}}).body
    assert.match(disabled, /Yönetilen abonelikler kullanılamıyor/)
    assert.doesNotMatch(disabled, /Abonelikleri kontrol et/)
    assert.equal(compiled.warnings.length, 0)
  } finally {
    globalThis.fetch = original
  }
})

test('Kick subscription panel rejects mismatched, incomplete and unsafe observations', () => {
  const valid = observation()
  assert.equal(panel.validSubscriptionView(valid, target), true)
  for (const invalid of [
    {...valid, local: {...valid.local, channel_id: 'b'.repeat(32)}},
    {...valid, local: {...valid.local, broadcaster_id: '9007199254740992'}},
    {...valid, local: {...valid.local, broadcaster_id: Number(target.broadcaster_id)}},
    {...valid, local: {...valid.local, event: 'livestream.status.updated'}},
    {...valid, local: {...valid.local, version: 2}},
    {...valid, local: {...valid.local, revision: Number.MAX_SAFE_INTEGER + 1}},
    {...valid, local: {...valid.local, state: 'present'}},
    {...valid, observed: 'present'},
    {...valid, matching_ids: ['id']},
    {...valid, observed: 'conflict', matching_ids: ['id', 'id']},
    {...valid, matching_ids: null},
    {...valid, local: {...valid.local, app_id: ''}},
  ]) assert.equal(panel.validSubscriptionView(invalid, target), false)
})

test('Kick subscription panel allows only exact explicit operations', () => {
  const actions = panel.subscriptionActions
  assert.deepEqual(actions(null, false, true), {create: false, deleteID: '', reconcileID: ''})
  assert.equal(actions(observation(), false, true).create, true)
  assert.equal(actions(observation(), false, false).create, false)
  assert.equal(actions(observation(), true, true).create, false)
  assert.deepEqual(actions(observation('create_pending'), false, true), {create: false, deleteID: '', reconcileID: ''})
  assert.deepEqual(actions(observation('create_pending', 'present', ['id']), true, true), {create: false, deleteID: '', reconcileID: 'id'})
  assert.deepEqual(actions(observation('create_pending', 'present', ['other'], 'id'), false, true), {create: false, deleteID: '', reconcileID: ''})
  assert.deepEqual(actions(observation('present', 'present', ['id'], 'id'), false, true), {create: false, deleteID: 'id', reconcileID: 'id'})
  assert.deepEqual(actions(observation('present', 'present', ['id'], 'id'), true, true), {create: false, deleteID: '', reconcileID: 'id'})
  assert.deepEqual(actions(observation('present', 'present', ['other'], 'id'), false, true), {create: false, deleteID: '', reconcileID: ''})
  assert.deepEqual(actions(observation('delete_pending', 'present', ['id'], 'id'), true, true), {create: false, deleteID: '', reconcileID: ''})
  assert.deepEqual(actions(observation('delete_pending', 'missing', [], 'id'), true, true), {create: false, deleteID: '', reconcileID: 'id'})
  assert.deepEqual(actions(observation('present', 'conflict', ['id', 'other'], 'id'), false, true), {create: false, deleteID: '', reconcileID: ''})
})
