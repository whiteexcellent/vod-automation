import { test } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { compile } from 'svelte/compiler'
import type { Health, Storage } from '../src/api.ts'
import { advanceFirstRun, backFirstRun, canGuideHandoff, capabilityState, chooseGuideIntent, chooseGuideProvider, currentReadiness, emptyFirstRunProgress, firstRunContext, firstRunDataId, firstRunScope, firstRunStorageKey, localGuideCapabilities, localGuideReadiness, readFirstRunProgress, readLocalReadiness, storageState, writeFirstRunProgress } from '../src/first-run.ts'
import type { FirstRunProgress, GuideStorage } from '../src/first-run.ts'

const health: Health = {status:'ok',version:'test',mode:'pc',instance_id:'instance',data_id:'data',paused:false,capabilities:{media_probe:{available:false,reason:'Setup-only'},local_assets:{available:true}}}
const disk: Storage = {free_bytes:100,reserve_bytes:20,max_import_bytes:1000}
const scope = firstRunScope(health,true,false)

test('offline and demo never claim real capabilities or Core identity', () => {
  assert(scope)
  for (const [online,demo] of [[false,false],[true,true],[false,true]]) {
    assert.equal(firstRunScope(health,online,demo),'')
    assert.equal(capabilityState(health,'local_assets',online,demo),'unknown')
  }
  assert.equal(firstRunScope({...health,instance_id:undefined},true,false),'')
  assert.equal(capabilityState(health,'media_probe',true,false),'unavailable')
  assert.equal(capabilityState(health,'local_assets',true,false),'available')
  assert.equal(capabilityState(health,'missing',true,false),'unknown')
})

test('disk snapshot distinguishes reserve and malformed or missing data', () => {
  assert.equal(storageState(disk),'available')
  for (const bytes of [0,19,20]) assert.equal(storageState({...disk,free_bytes:bytes}),'unavailable')
  for (const bytes of [-1,NaN,Infinity,2**53]) assert.equal(storageState({...disk,free_bytes:bytes}),'unknown')
  assert.equal(storageState(null),'unknown')
})

test('local check reads only health, storage, health in sequence', async () => {
  const calls: string[] = []
  const value = await readLocalReadiness({health:async()=>{calls.push('health');return health},storage:async()=>{calls.push('storage');return disk}},scope,()=>42)
  assert.deepEqual(calls,['health','storage','health'])
  assert.equal(value.checkedAt,42)
  assert.equal(currentReadiness(value,scope),value)
  assert.equal(currentReadiness(value,''),null)
  assert.equal(currentReadiness(value,firstRunScope({...health,data_id:'other'},true,false)),null)
})

test('storage failure leaves readiness unknown, with verified local response', async () => {
  const value = await readLocalReadiness({health:async()=>health,storage:async()=>{throw new Error('missing')}},scope)
  assert.equal(value.storage,null)
  assert.equal(value.health,health)
})

test('different Core before or after disk check is rejected, missing scope performs no reads', async () => {
  let count = 0
  const readers = {health:async()=>{count++;return {...health,instance_id:'other'}},storage:async()=>{throw new Error('must not call')}}
  await assert.rejects(readLocalReadiness(readers,''),/missing Core identity/)
  assert.equal(count,0)
  await assert.rejects(readLocalReadiness(readers,scope),/Core changed/)
  assert.equal(count,1)
  let checks=0
  await assert.rejects(readLocalReadiness({health:async()=>++checks===1?health:{...health,data_id:'other'},storage:async()=>disk},scope),/Core changed/)
  assert.equal(checks,2)
})

function memoryStorage() {
  const records = new Map<string,string>()
  const storage: GuideStorage = {getItem:key=>records.get(key)??null,setItem:(key,value)=>{records.set(key,value)}}
  return {records,storage}
}

function advance(p: FirstRunProgress, reviewed = false, skipped = false): FirstRunProgress {
  const result = advanceFirstRun(p,'tr',reviewed,skipped)
  assert(result)
  return result
}

test('data progress survives a new instance while local evidence does not, and never crosses to another data identity', () => {
  const {records,storage} = memoryStorage()
  const p = chooseGuideIntent(advance(emptyFirstRunProgress()),'local')
  assert.equal(firstRunDataId(health,true,false),'data')
  assert.equal(writeFirstRunProgress(storage,'data',p),'saved')
  const restarted = {...health,instance_id:'restarted'}
  assert.equal(firstRunDataId(restarted,true,false),'data')
  assert.notEqual(firstRunScope(restarted,true,false),scope)
  assert.deepEqual(readFirstRunProgress(storage,firstRunDataId(restarted,true,false)),{progress:p,status:'saved'})
  assert.deepEqual(readFirstRunProgress(storage,'other'),{progress:emptyFirstRunProgress(),status:'new'})
  assert.deepEqual(readFirstRunProgress(storage,'Data'),{progress:emptyFirstRunProgress(),status:'new'})
  assert.equal(records.size,1)
  // Only choices and navigation are serialized; no health, disk, path, account or evidence.
  assert.deepEqual(JSON.parse(records.get(firstRunStorageKey('data'))!),{schema:1,dataId:'data',progress:p})
})

test('demo, offline, missing or malformed identities cannot read or overwrite a live guide record', () => {
  const {records,storage} = memoryStorage()
  const p = advance(emptyFirstRunProgress())
  writeFirstRunProgress(storage,'data',p)
  const original = records.get(firstRunStorageKey('data'))
  for (const [h,online,demo] of [[health,false,false],[health,true,true],[{...health,instance_id:undefined},true,false],[{...health,data_id:' data'},true,false],[{...health,data_id:'\u0000'},true,false],[{...health,data_id:42},true,false]] as [Health,boolean,boolean][]) {
    const id = firstRunDataId(h,online,demo)
    assert.equal(id,'')
    assert.equal(readFirstRunProgress(storage,id).status,'ephemeral')
    assert.equal(writeFirstRunProgress(storage,id,emptyFirstRunProgress()),'ephemeral')
  }
  assert.equal(records.get(firstRunStorageKey('data')),original)
  assert.notEqual(firstRunContext('',true),firstRunContext('',false))
  assert.notEqual(firstRunContext('demo',false),firstRunContext('',true))
  assert.notEqual(firstRunStorageKey('a:b'),firstRunStorageKey('a'))
})

test('malformed, foreign, out-of-order or oversized browser drafts fail closed without implicit writes', () => {
  const {records,storage} = memoryStorage()
  const key = firstRunStorageKey('data')
  const p = advance(emptyFirstRunProgress())
  for (const raw of ['{','null','x'.repeat(2049),JSON.stringify({schema:2,dataId:'data',progress:p}),JSON.stringify({schema:1,dataId:'other',progress:p}),JSON.stringify({schema:1,dataId:'data',progress:{...p,step:7,completed:true}}),JSON.stringify({schema:1,dataId:'data',progress:{...p,health}}),JSON.stringify({schema:1,dataId:'data',progress:{...p,intent:'local',kick:'later',youtube:'skip'}})]) {
    records.set(key,raw)
    assert.deepEqual(readFirstRunProgress(storage,'data'),{progress:emptyFirstRunProgress(),status:'invalid'})
    assert.equal(records.get(key),raw)
  }
  assert.equal(writeFirstRunProgress(storage,'data',{...p,step:7}),'invalid')
  assert.equal(writeFirstRunProgress(storage,'data',p),'saved')
  assert.deepEqual(readFirstRunProgress(storage,'data').progress,p)
  const broken = {getItem(){throw Error('blocked')},setItem(){throw Error('quota')}}
  assert.equal(readFirstRunProgress(broken,'data').status,'unavailable')
  assert.equal(writeFirstRunProgress(broken,'data',p),'unavailable')
  assert.equal(readFirstRunProgress(null,'data').status,'unavailable')
})

test('local-only walkthrough explicitly skips both providers, and each local check needs review or skip', () => {
  let p = advance(emptyFirstRunProgress())
  assert.equal(p.language,'tr')
  assert.equal(advanceFirstRun(p,'tr'),null)
  p = chooseGuideIntent(p,'local')
  assert.equal(p.kick,'skip'); assert.equal(p.youtube,'skip')
  p = advance(p)
  assert.equal(advanceFirstRun(p,'tr'),null)
  p = advance(p,false,true)
  assert.equal(p.system,'skipped')
  assert.equal(canGuideHandoff(p,'kick','data'),false)
  assert.equal(chooseGuideProvider(p,'kick','later'),p)
  p = advance(p)
  assert.equal(canGuideHandoff(p,'youtube','data'),false)
  p = advance(advance(p))
  assert.equal(p.step,6)
  assert.equal(advanceFirstRun(p,'tr'),null)
  p = advance(p,true)
  assert.equal(p.test,'reviewed')
  assert.equal(p.completed,false)
  p = advance(p)
  assert.equal(p.step,7); assert.equal(p.completed,true)
  assert.equal(backFirstRun(p).completed,false)
  assert.equal(advanceFirstRun(backFirstRun(p),'tr'),null) // an old review is not a new snapshot
})

test('optional integrations require explicit choices; handoff is allowed only at the matching step with exact live identity', () => {
  let p = advance(emptyFirstRunProgress())
  p = chooseGuideIntent(chooseGuideIntent(p,'local'),'integrations')
  assert.equal(p.kick,''); assert.equal(p.youtube,'')
  p = advance(advance(p,true),true)
  assert.equal(p.step,3)
  assert.equal(advanceFirstRun(p,'en'),null)
  assert.equal(canGuideHandoff(p,'kick',''),false)
  assert.equal(canGuideHandoff(p,'youtube','data'),false)
  assert.equal(canGuideHandoff(p,'kick','data'),true)
  p = chooseGuideProvider(p,'kick','later')
  p = advance(p)
  assert.equal(advanceFirstRun(p,'en'),null)
  assert.equal(canGuideHandoff(p,'youtube','data'),true)
  p = chooseGuideProvider(p,'youtube','skip')
  p = advance(p)
  assert.equal(p.kick,'later'); assert.equal(p.youtube,'skip')
  assert.equal(canGuideHandoff(p,'youtube','data'),false)
  while (p.step > 1) p = backFirstRun(p)
  p = chooseGuideIntent(p,'local')
  assert.equal(p.kick,'skip'); assert.equal(p.youtube,'skip')
  p = chooseGuideIntent(p,'integrations')
  assert.equal(p.kick,''); assert.equal(p.youtube,'')
})

test('local editing prerequisites need all capability and disk observations; reports from a former instance are unknown', async () => {
  const ready = {...health,capabilities:Object.fromEntries(localGuideCapabilities.map(key=>[key,{available:true}]))}
  const check = (h:Health,s:Storage) => readLocalReadiness({health:async()=>h,storage:async()=>s},scope)
  const verified = await check(ready,disk)
  assert.equal(localGuideReadiness(verified,scope),'available')
  assert.equal(localGuideReadiness(verified,firstRunScope({...health,instance_id:'other'},true,false)),'unknown')
  assert.equal(localGuideReadiness(null,scope),'unknown')
  assert.equal(localGuideReadiness(await check({...ready,capabilities:{}},disk),scope),'unknown')
  assert.equal(localGuideReadiness(await check({...ready,capabilities:{...ready.capabilities,media_export:{available:false}}},disk),scope),'unavailable')
  assert.equal(localGuideReadiness(await check(ready,{...disk,free_bytes:20}),scope),'unavailable')
  assert.equal(localGuideReadiness(await check(ready,{...disk,free_bytes:NaN}),scope),'unknown')
})

test('first-run panel keeps local check focusable, guards duplicate activation and reports truthful TR/EN outcomes', async () => {
  const source = readFileSync(new URL('../src/FirstRunPanel.svelte', import.meta.url), 'utf8')
  const server = compile(source,{filename:'FirstRunPanel.svelte',generate:'server'})
  const client = compile(source,{filename:'FirstRunPanel.svelte',generate:'client'})
  assert.deepEqual(server.warnings,[])
  assert.deepEqual(client.warnings,[])
  const code = server.js.code.replace(/from '([^']+)'/g,(_,specifier:string) => {
    // The component policy uses the real first-run module. The unrelated
    // API class has parameter properties that Node strip-only cannot load;
    // keep this fixture offline and fail if the component invokes an API.
    const resolved = specifier === './api'
      ? 'data:text/javascript,'+encodeURIComponent('export const api = new Proxy({}, {get(){throw Error("Unexpected API access in first-run policy fixture")}})')
      : specifier === './first-run'
        ? new URL('../src/first-run.ts',import.meta.url).href
        : import.meta.resolve(specifier)
    return 'from '+JSON.stringify(resolved)
  })
  const {localCheckPresentation: present} = await import('data:text/javascript;base64,'+Buffer.from(code).toString('base64'))
  const ready = {...health,capabilities:Object.fromEntries(localGuideCapabilities.map(key=>[key,{available:true}]))}
  const check = (h:Health,s:Storage) => readLocalReadiness({health:async()=>h,storage:async()=>s},scope)
  const good = await check(ready,disk)
  const low = await check(ready,{...disk,free_bytes:disk.reserve_bytes})
  const missing = await check(ready,{...disk,free_bytes:NaN})
  const missingCapability = await check({...ready,capabilities:{}},disk)
  for(const lang of ['en','tr'] as const){
    const show = (s:string,contextReady:boolean,busy:boolean,failed:boolean,result:typeof good|null) => present(lang,s,contextReady,busy,failed,result)
    const english = lang === 'en'
    const current = show(scope,true,false,false,good)
    assert.equal(current.canCheck,true)
    assert.match(current.message,english?/reported available.*No render or upload/:/kullanılabilir olarak bildirildi.*Render veya yükleme/)
    assert.equal(current.diskAdvice,'')
    const checking = show(scope,true,true,false,good)
    assert.equal(checking.canCheck,false)
    assert.match(checking.message,english?/Checking local Core and disk/:/Yerel çekirdek ve disk kontrol ediliyor/)
    assert.equal(checking.diskAdvice,'')
    const blocked = show('',true,false,false,good)
    assert.equal(blocked.canCheck,false)
    assert.match(blocked.message,english?/verified Core identity is required/:/doğrulanmış çekirdek kimliği gerekir/)
    assert.equal(show(scope,false,false,false,good).canCheck,false)
    const failed = show(scope,true,false,true,good)
    assert.equal(failed.canCheck,true)
    assert.match(failed.message,english?/Local check failed/:/Yerel kontrol başarısız/)
    assert.equal(failed.diskAdvice,'')
    const old = show(firstRunScope({...health,instance_id:'restarted'},true,false),true,false,false,good)
    assert.match(old.message,english?/No current local snapshot/:/Güncel yerel kontrol sonucu yok/)
    assert.equal(old.diskAdvice,'')
    const insufficient = show(scope,true,false,false,low)
    assert.match(insufficient.message,english?/does not establish editing readiness/:/kurguya hazır olunduğunu göstermez/)
    assert.match(insufficient.diskAdvice,english?/Avoid starting new media jobs.*without deleting Studio data/:/Yeni medya işi başlatmayın.*Studio verilerini silmeden/)
    const unknown = show(scope,true,false,false,missing)
    assert.match(unknown.message,english?/prerequisites are unknown/:/ön koşullar bilinmiyor/)
    assert.match(unknown.diskAdvice,english?/Disk capacity could not be verified/:/Disk kapasitesi doğrulanamadı/)
    assert.equal(show(scope,true,false,false,missingCapability).diskAdvice,'')
    assert.match(show(scope,true,false,false,missingCapability).message,english?/prerequisites are unknown/:/ön koşullar bilinmiyor/)
  }
  // A native disabled attribute would remove focus during the async check.
  // The actual event handler must use the same guard as aria-disabled.
  const button = source.match(/<button[^>]*onclick=\{check\}[^>]*>/)?.[0]
  assert(button)
  assert.match(button,/aria-disabled=\{!checkPresentation.canCheck\}/)
  assert.match(button,/aria-describedby=\{checkStatusId\}/)
  assert.doesNotMatch(button,/\sdisabled(?:=|\s|>)/)
  assert.match(source,/async function check\(\)\s*\{\s*if \(!checkPresentation\.canCheck/)
  assert.match(source,/<p id=\{checkStatusId\} role="status" aria-live="polite" aria-atomic="true"[^>]*>\{checkPresentation\.message\}/)
  assert.match(source,/\{#if checkPresentation.diskAdvice\}[^\n]*\{checkPresentation.diskAdvice\}/)
})
