import test from 'node:test'
import assert from 'node:assert/strict'
import fs from 'node:fs'
import path from 'node:path'

const root = process.cwd()
const read = file => fs.readFileSync(path.join(root, file), 'utf8')
const openapi = JSON.parse(read('docs/openapi.json'))
const apiSource = read('web/src/api.ts')
const remoteClient = read('web/src/remote-transfer.ts')
const inventorySource = read('internal/assets/inventory.go')
const remoteInventorySource = read('internal/core/remote_agent_inventory.go')
const remoteHandlerSource = read('internal/core/remote.go')

function registeredApiRoutes() {
  const coreDir = path.join(root, 'internal/core')
  const files = fs.readdirSync(coreDir).filter(name => name.endsWith('.go') && !name.endsWith('_test.go'))
  const routes = []
  const nonApi = []
  const literal = /mux\.HandleFunc\(\s*"(?<route>(?:(?:GET|POST|PUT|PATCH|DELETE|HEAD|OPTIONS) )?\/[^"]+)"\s*,/g
  for (const file of files) {
    const source = fs.readFileSync(path.join(coreDir, file), 'utf8')
    for (const match of source.matchAll(literal)) {
      const route = match.groups.route
      if (/^(?:GET|POST|PUT|PATCH|DELETE|HEAD|OPTIONS) \/api\/v1\//.test(route)) {
        const [method, pathname] = route.split(' ', 2)
        routes.push({ method: method.toLowerCase(), path: pathname.slice('/api/v1'.length), source: file })
      } else {
        nonApi.push({ route, source: file })
      }
    }
  }

  // youtube_library.go registers this exact literal suffix for each member of
  // the server-owned finite list. Keep the derivation explicit in the audit.
  const youtube = read('internal/core/youtube_library.go')
  assert.match(youtube, /for _, kind := range \[\]string\{"videos", "playlists"\}/)
  assert.match(youtube, /mux\.HandleFunc\("GET \/api\/v1\/youtube\/accounts\/\{id\}\/"\+kind/)
  for (const kind of ['videos', 'playlists']) {
    routes.push({ method: 'get', path: `/youtube/accounts/{id}/${kind}`, source: 'youtube_library.go finite kind loop' })
  }

  // Support reports use mux.Handle because the bounded authenticated handler
  // is an http.Handler rather than a HandleFunc. Derive the finite route from
  // the exported constant and assert its exact registration.
  const support = read('internal/core/support_report.go')
  const coreHTTP = read('internal/core/http.go')
  assert.match(support, /SupportReportPath\s*=\s*"\/api\/v1\/diagnostics\/support-report"/)
  assert.match(coreHTTP, /mux\.Handle\("POST "\+SupportReportPath,\s*s\.SupportReport\)/)
  routes.push({ method: 'post', path: '/diagnostics/support-report', source: 'http.go SupportReportPath finite constant' })
  return { routes, nonApi }
}

test('every literal Core API route has one OpenAPI operation and every operation is registered', () => {
  const { routes, nonApi } = registeredApiRoutes()
  const routeKeys = routes.map(({ method, path }) => `${method} ${path}`)
  assert.equal(new Set(routeKeys).size, routeKeys.length, 'duplicate registered API route')
  const operations = []
  for (const [pathname, pathItem] of Object.entries(openapi.paths)) {
    for (const method of ['get', 'post', 'put', 'patch', 'delete', 'head', 'options', 'trace']) {
      if (pathItem[method]) operations.push(`${method} ${pathname}`)
    }
  }
  assert.equal(new Set(operations).size, operations.length, 'duplicate OpenAPI operation')
  assert.deepEqual(routeKeys.sort(), operations.sort(), 'registered routes and OpenAPI operations must match exactly')

  // Explicitly justified non-API registrations: the static fallback belongs to
  // Core's web UI; the Kick webhook is served on a separate listener.
  assert.deepEqual(nonApi.sort((a, b) => a.route.localeCompare(b.route)), [
    { route: 'POST /webhooks/kick', source: 'kickchat.go' }
  ])
  assert.match(read('internal/core/kickchat.go'), /func WebhookHandler[\s\S]*?mux\.HandleFunc\("POST \/webhooks\/kick"/)
  assert.match(read('internal/core/http.go'), /mux\.HandleFunc\("\/", s\.static\)/)

  // The accounts collection is used by the UI and is registered only when the
  // YouTube manager is configured. Video/playlist routes come from the finite loop.
  assert.match(apiSource, /youtubeAccounts:\s*\(\)\s*=>\s*request<\{items:YouTubeAccount\[\]\}>\('\/youtube\/accounts'\)/)
  assert.match(read('web/src/WorkflowPanel.svelte'), /api\.youtubeAccounts\(\)/)
})

test('StorageInventory documents the full additive read-only inventory contract', () => {
  const schema = openapi.components.schemas.StorageInventory
  const fields = [
    'scope', 'accounting', 'cleanup_authorized', 'observed_logical',
    'observed_by_class', 'by_producer_channel', 'unassigned_catalog',
    'channel_overflow_catalog', 'job_associated_media', 'unknown_entries',
    'non_regular_entries'
  ]
  for (const field of fields) {
    assert.ok(schema.properties[field], `StorageInventory missing ${field}`)
    assert.ok(schema.required.includes(field), `current Core always emits ${field}`)
  }
  assert.equal(schema.properties.scope.const, 'media_root_direct_entries')
  assert.equal(schema.properties.accounting.const, 'logical_metadata_only')
  assert.equal(schema.properties.cleanup_authorized.const, false)
  assert.equal(schema.properties.by_producer_channel.maxProperties, 200)
  assert.equal(schema.properties.observed_by_class.maxProperties, 32)
  assert.match(schema.properties.orphans.description, /candidates only[\s\S]*never authorizes deletion/i)
  assert.match(schema.properties.job_associated_media.description, /not a cleanup receipt/i)

  const match = apiSource.match(/export interface StorageInventory \{([\s\S]*?)\n\}/)
  assert.ok(match, 'StorageInventory TypeScript interface exists')
  const properties = [...match[1].matchAll(/^\s*(\w+)(\?)\s*:/gm)]
  assert.ok(properties.length >= 18, 'legacy and additive inventory properties are present')
  assert.doesNotMatch(match[1], /^\s*\w+(?<!\?)\s*:/m, 'every StorageInventory property is optional')
  assert.match(match[1], /cleanup_authorized\?: false/)
  assert.match(match[1], /orphans\?: StorageInventoryCandidateFinding/)
  assert.match(match[1], /by_producer_channel\?: Record<string, InventoryUsage>/)
  assert.match(apiSource, /interface StorageInventoryCandidateFinding/)
})

test('paged recovery route and exact detail route match live cursor and identity fences', () => {
  const pagePath = openapi.paths['/remote/agent/recovery-page']?.get
  const detailPath = openapi.paths['/remote/agent/{id}/recovery']?.get
  assert.ok(pagePath, 'paged recovery GET route documented')
  assert.ok(detailPath, 'exact recovery detail GET route documented')

  const cursor = pagePath.parameters.find(p => p.name === 'cursor')
  assert.equal(cursor.in, 'query')
  assert.equal(cursor.required, false)
  assert.equal(cursor.schema.oneOf[0].const, '')
  assert.match(cursor.schema.oneOf[1].pattern, /42/)
  assert.equal(pagePath.responses['200'].content['application/json'].schema.$ref, '#/components/schemas/AgentRecoveryPageResponse')

  const id = detailPath.parameters.find(p => p.name === 'id')
  assert.equal(id.in, 'path')
  assert.equal(id.required, true)
  assert.equal(id.schema.pattern, '^[A-Za-z0-9_-]{42}[AEIMQUYcgkosw048]$')
  assert.equal(detailPath.responses['200'].content['application/json'].schema.$ref, '#/components/schemas/AgentRecoveryDetailResponse')
  assert.equal(detailPath.parameters.some(p => p.in === 'query'), false, 'detail handler rejects every query string')

  for (const operation of [pagePath, detailPath]) {
    for (const name of ['X-VOD-Data-ID', 'X-VOD-Instance-ID']) {
      const header = operation.parameters.find(p => p.name === name)
      assert.equal(header?.in, 'header')
      assert.equal(header?.required, false, 'the global handler validates a supplied fence; it does not require it')
      assert.match(header.description, /not authentication/i)
    }
    assert.equal(operation.security, undefined, 'no authentication scheme is implied by local identity fences')
  }

  const pageSchema = openapi.components.schemas.AgentRecoveryPageResponse
  assert.equal(pageSchema.properties.advisory.const, true)
  assert.equal(pageSchema.properties.jobs.maxItems, 128)
  assert.equal(pageSchema.properties.next_cursor.oneOf[0].const, '')
  assert.match(pageSchema.description, /1,024/)
  assert.match(pagePath.description, /single-use/i)
  assert.match(pagePath.description, /2 minutes/i)
  assert.match(pagePath.description, /10-second/)
  assert.match(detailPath.description, /30-minute/)
  assert.equal(openapi.components.schemas.AgentRecoveryDetailResponse.properties.job.$ref, '#/components/schemas/AgentRecoveryStatus')

  assert.match(remoteInventorySource, /agentInventoryCursorTTL\s*=\s*2 \* time\.Minute/)
  assert.match(remoteClient, /RECOVERY_CURSOR_TTL_MS\s*=\s*120_000/)
  assert.match(remoteHandlerSource, /context\.WithTimeout\(r\.Context\(\), 10\*time\.Second\)/)
  assert.match(remoteHandlerSource, /context\.WithTimeout\(r\.Context\(\), 30\*time\.Minute\)/)
  assert.match(remoteHandlerSource, /len\(query\) > 1 \|\| \(len\(query\) == 1 && len\(query\["cursor"\]\) != 1\)/)
  assert.match(remoteClient, /'X-VOD-Instance-ID':ctx\.instanceId/)
  assert.match(remoteClient, /'X-VOD-Data-ID':ctx\.dataId/)
  assert.match(read('internal/core/remote_agent_inventory.go'), /agentInventoryMaxEntries\s*=\s*1024/)
  assert.match(read('internal/core/remote_agent_inventory.go'), /agentInventoryMaxRecords\s*=\s*128/)
  assert.match(read('internal/core/http.go'), /id := r\.Header\.Get\("X-VOD-Instance-ID"\)/)
  assert.match(read('internal/core/http.go'), /expected := r\.Header\.Get\("X-VOD-Data-ID"\)/)
})

test('inventory source limits and advisory classifications match the published schema', () => {
  assert.match(inventorySource, /inventoryChannelLimit\s*=\s*200/)
  assert.match(inventorySource, /inventoryEntryLimit\s*=\s*100000/)
  assert.match(inventorySource, /CleanupAuthorized\s+bool\s+`json:"cleanup_authorized"`/)
  assert.match(inventorySource, /class = "orphan_media_candidate"/)
  assert.match(inventorySource, /class = "job_associated_media_candidate"/)
  assert.match(inventorySource, /CleanupAuthorized\s+bool\s+`json:"cleanup_authorized"`/)
  assert.doesNotMatch(inventorySource, /CleanupAuthorized\s*:\s*true/, 'inventory never grants cleanup authorization')
  assert.match(apiSource, /cleanup_authorized\?: false/, 'client contract cannot represent cleanup authorization as true')
})

test('remote jobs expose the immutable payload revision used by transfer fences', () => {
  const schema = openapi.components.schemas.RemoteJob
  assert.equal(schema.properties.payload_sha256.pattern, '^[0-9a-f]{64}$')
  assert.ok(schema.required.includes('payload_sha256'))
  assert.match(schema.properties.payload_sha256.description, /immutable payload revision/i)
  assert.match(remoteClient, /payload_sha256:string/)
  assert.match(remoteClient, /r\.payload_sha256!==job\.payload_sha256/)
  assert.match(remoteClient, /fetcher:typeof fetch=adminFetch/)
  assert.match(remoteClient, /adminSession\.view\(\)\.generation/)
})
test('diagnostics health and support report routes document their authenticated local contracts',()=>{
  const health=openapi.paths['/diagnostics/health']?.get
  const report=openapi.paths['/diagnostics/support-report']?.post
  assert.ok(health,'diagnostics health GET is documented')
  assert.ok(report,'support report POST is documented')
  assert.equal(health.responses['200'].content['application/json'].schema.$ref,'#/components/schemas/DiagnosticsHealth')
  assert.match(health.description,/authenticated local AdminGate/)
  assert.equal(report.requestBody.content['application/json'].schema.$ref,'#/components/schemas/SupportReportRequest')
  assert.equal(report.responses['200'].content['application/json'].schema.$ref,'#/components/schemas/SupportReportJSON')
  assert.equal(report.responses['200'].content['application/zip'].schema.format,'binary')
  assert.equal(report.parameters.some(p=>p.name==='Accept'&&p.required===false),true)
  assert.equal(openapi.components.schemas.DiagnosticsHealth.properties.samples.required.length,13)
  assert.equal(openapi.components.schemas.SupportReportRequest.properties.consent.const,true)
  assert.equal(openapi.components.schemas.SupportReportRequest.properties.max_events.maximum,1024)
  assert.equal(openapi.components.schemas.SupportReportJSON.additionalProperties,false)
  assert.match(openapi.components.schemas.Health.properties.capabilities.description,/support_report/)
})
