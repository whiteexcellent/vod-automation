// Test-only startup contract. Core requires a fixed canonical loopback
// origin; its own instance/data checks must still confirm ownership.
import { createServer } from 'node:net'

export async function localCoreListen() {
  const probe = createServer()
  await new Promise((resolve, reject) => {
    probe.once('error', reject)
    probe.listen(0, '127.0.0.1', resolve)
  })
  const address = probe.address()
  await new Promise((resolve, reject) => probe.close(error => error ? reject(error) : resolve()))
  if (!address || typeof address === 'string' || address.address !== '127.0.0.1' ||
      !Number.isInteger(address.port) || address.port < 1 || address.port > 65535) {
    throw Error('Invalid fixture loopback address')
  }
  // The probe is closed before spawn. A competing bind must cause startup
  // failure, not adoption of the competing process.
  return '127.0.0.1:' + address.port
}

export function localMutationHeaders(url, method = 'GET') {
  const target = new URL(url)
  if (target.protocol !== 'http:' || target.hostname !== '127.0.0.1' ||
      target.username || target.password || !target.port) {
    throw Error('Fixture request must use a canonical HTTP loopback port')
  }
  return ['POST', 'PUT', 'PATCH', 'DELETE'].includes(method.toUpperCase()) ? { Origin: target.origin } : {}
}
