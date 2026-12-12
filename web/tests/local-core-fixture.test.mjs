import assert from 'node:assert/strict'
import { createServer } from 'node:net'
import { test } from 'node:test'
import { localCoreListen, localMutationHeaders } from './local-core-fixture.mjs'

test('fixture obtains and releases a canonical nonzero loopback port', async () => {
  const listen = await localCoreListen()
  assert.match(listen, /^127\.0\.0\.1:[1-9]\d{0,4}$/)
  const port = Number(listen.split(':')[1])
  assert(port <= 65535)
  const server = createServer()
  // The address probe must not keep its port occupied.
  await new Promise((resolve, reject) => {
    server.once('error', reject)
    server.listen(port, '127.0.0.1', resolve)
  })
  await new Promise((resolve, reject) => server.close(error => error ? reject(error) : resolve()))
})

test('fixture writes include the exact same origin; reads do not', () => {
  const url = 'http://127.0.0.1:18765/api/v1/jobs'
  for (const method of ['POST', 'PUT', 'PATCH', 'DELETE', 'post'])
    assert.deepEqual(localMutationHeaders(url, method), { Origin: 'http://127.0.0.1:18765' })
  for (const method of ['GET', 'HEAD'])
    assert.deepEqual(localMutationHeaders(url, method), {})
  for (const invalid of ['http://localhost:18765', 'http://example.com:18765', 'https://127.0.0.1:18765', 'http://user@127.0.0.1:18765', 'http://127.0.0.1'])
    assert.throws(() => localMutationHeaders(invalid, 'POST'))
})
