// Read the live ledger and roadmap together. Fail on missing, reordered,
// conflicting or unlinked requirements rather than reporting a percentage.
import {readFileSync} from 'node:fs'
import {execFileSync} from 'node:child_process'
import {fileURLToPath} from 'node:url'
import assert from 'node:assert/strict'

const cwd = fileURLToPath(new URL('../', import.meta.url))
const git = (...args) => execFileSync('git', args, {cwd, encoding:'utf8'}).trimEnd()
const table = (file, prefix) => readFileSync(new URL('../docs/'+file+'.md',import.meta.url),'utf8')
  .split(/\r?\n/).filter(line=>line.startsWith('| '+prefix))
  .map(line=>line.split('|').slice(1,-1).map(s=>s.trim()))
const tasks = table('ROADMAP','V1-')
const ledger = table('V1-EXECUTION-PLAN','V1-')
const gates = table('V1-ACCEPTANCE','A').filter(r=>r.length===4 && /^A\d\d$/.test(r[0]))
const status = {M:'TODO',P:'IN_PROGRESS',I:'IMPLEMENTED',V:'VERIFIED',B:'BLOCKED',D:'DEFERRED'}
assert.equal(tasks.length,93)
assert.equal(ledger.length,tasks.length)
assert.equal(new Set(tasks.map(r=>r[0])).size,93)
assert.deepEqual(gates.map(r=>r[0]),Array.from({length:32},(_,i)=>'A'+String(i+1).padStart(2,'0')))
const stages=new Set(), mapped=new Set()
const byStatus=Object.fromEntries(Object.values(status).map(s=>[s,0]))
const items=tasks.map(([id,title,state],i)=>{
  const [key,label,code,owner,evidence,remaining,refs]=ledger[i]
  const stage=Number(id.slice(3).split('.')[0])-3
  stages.add(stage)
  assert.equal(key,id+' ('+stage+')')
  assert.equal(title,label,id)
  assert.equal(status[code],state,id)
  assert.ok(owner && evidence && remaining && refs,id)
  const ids=refs==='A01-A32'?gates.map(r=>r[0]):refs.split(/ +/)
  for(const ref of ids){
    assert.ok(gates.some(r=>r[0]===ref),id+' '+ref)
    mapped.add(ref)
  }
  if(state==='VERIFIED') assert.match(evidence,/\b[0-9a-f]{7,40}\b.*PASS/,id)
  byStatus[state]++
  return {order:i+1,id,stage,title,state,owner,evidence,remaining,gates:ids}
})
assert.deepEqual([...stages],Array.from({length:24},(_,i)=>i))
assert.equal(mapped.size,32)
const files=git('ls-files','-z').split('\0').filter(Boolean)
const excluded=/(^|\/)(?:\.legacy-local|\.cache|\.tools|dist|node_modules|build|data)(\/|$)|\.(?:db|sqlite3?|key|dpapi|aesgcm|pfx|log|exe|p12)$|(^|\/)\.env(?:$|\.(?!example$))/i
assert.deepEqual(files.filter(f=>excluded.test(f)),[],'local files in source control')
assert.equal(git('ls-files','-ci','--exclude-standard'),'','ignored paths are tracked')
const stats={head:git('rev-parse','HEAD'),files:files.length,tasks:tasks.length,stages:stages.size,byStatus,
  acceptance:gates.length,open:gates.filter(r=>r[3]==='Açık').length}
if(process.argv.includes('--json')) console.log(JSON.stringify({...stats,items,gates},null,2))
else {
  console.log(stats)
  const list=process.argv.includes('--all')?items:items.filter(x=>x.state!=='VERIFIED').slice(0,3)
  for(const item of list) console.log(item.order,item.id,item.state,item.title)
}
