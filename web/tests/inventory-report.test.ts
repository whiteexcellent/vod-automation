import {test} from 'node:test'
import assert from 'node:assert/strict'
import {
  InventoryRequestFence,
  isInventoryEmpty,
  parseInventoryReport
} from '../src/inventory-report.ts'

const channel='c'.repeat(32)
const id='a'.repeat(32)

function report(){
  return {
    catalog:{files:3,bytes:30},
    registered_disk:{files:2,bytes:20},
    checkpoint_artifacts:{files:0,bytes:0},
    by_type:{'video/mp4':{files:3,bytes:30}},
    by_role:{source:{files:3,bytes:30}},
    missing:{count:1,examples:[id]},
    changed:{count:1,examples:['b'.repeat(32)]},
    orphans:{count:1,examples:['e'.repeat(32)+'.mp4']},
    other_entries:2,
    duplicate_copies:{count:1,bytes:10,examples:[]},
    scope:'media_root_direct_entries',
    accounting:'logical_metadata_only',
    cleanup_authorized:false,
    observed_logical:{files:5,bytes:45},
    observed_by_class:{
      registered_vod:{files:2,bytes:20},
      orphan_media_candidate:{files:1,bytes:10},
      job_associated_media_candidate:{files:1,bytes:10},
      unknown:{files:1,bytes:5}
    },
    by_producer_channel:{[channel]:{files:2,bytes:20}},
    unassigned_catalog:{files:1,bytes:10},
    channel_overflow_catalog:{files:0,bytes:0},
    job_associated_media:{count:1,examples:['d'.repeat(32)+'.mp4']},
    unknown_entries:2,
    non_regular_entries:1
  }
}

test('parses the additive media-root contract and keeps missing, changed and unknown distinct',()=>{
  const parsed=parseInventoryReport(report())
  assert.equal(parsed.ok,true)
  if(!parsed.ok)return
  assert.equal(parsed.report.scope,'media_root_direct_entries')
  assert.equal(parsed.report.accounting,'logical_metadata_only')
  assert.equal(parsed.report.cleanupAuthorized,false)
  assert.equal(parsed.report.missing.count,1)
  assert.equal(parsed.report.changed.count,1)
  assert.equal(parsed.report.unknownEntries,2)
  assert.equal(parsed.report.nonRegularEntries,1)
  assert.equal(parsed.report.unregisteredMedia.count,1)
  assert.equal(parsed.report.jobAssociatedMedia.count,1)
  assert.deepEqual(parsed.report.producerChannels,[{channelId:channel,usage:{files:2,bytes:20}}])
  assert.equal(parsed.report.channelOverflowCatalog.files,0)
  assert.equal(isInventoryEmpty(parsed.report),false)
})

test('reports an empty but complete inventory separately from an unloaded report',()=>{
  const empty={
    catalog:{files:0,bytes:0},registered_disk:{files:0,bytes:0},checkpoint_artifacts:{files:0,bytes:0},
    by_type:{},by_role:{},missing:{count:0,examples:[]},changed:{count:0,examples:[]},
    orphans:{count:0,examples:[]},other_entries:0,duplicate_copies:{count:0,bytes:0,examples:[]},
    scope:'media_root_direct_entries',accounting:'logical_metadata_only',cleanup_authorized:false,
    observed_logical:{files:0,bytes:0},observed_by_class:{},by_producer_channel:{},
    unassigned_catalog:{files:0,bytes:0},channel_overflow_catalog:{files:0,bytes:0},
    job_associated_media:{count:0,examples:[]},unknown_entries:0,non_regular_entries:0
  }
  const parsed=parseInventoryReport(empty)
  assert.equal(parsed.ok,true)
  if(parsed.ok)assert.equal(isInventoryEmpty(parsed.report),true)
})

test('rejects an old or incomplete response without presenting partial legacy totals',()=>{
  const old={catalog:{files:1,bytes:1},registered_disk:{files:1,bytes:1}}
  assert.deepEqual(parseInventoryReport(old),{ok:false,reason:'incomplete'})
  const missing={...report()}
  delete (missing as Record<string,unknown>).observed_logical
  assert.deepEqual(parseInventoryReport(missing),{ok:false,reason:'incomplete'})
})

test('rejects an unexpected scope, cleanup authorization and malformed values',()=>{
  assert.deepEqual(parseInventoryReport({...report(),scope:'all_roots'}),{ok:false,reason:'unsupported_scope'})
  assert.deepEqual(parseInventoryReport({...report(),cleanup_authorized:true}),{ok:false,reason:'cleanup_authorized'})
  assert.deepEqual(parseInventoryReport({...report(),unknown_entries:-1}),{ok:false,reason:'malformed'})
  assert.deepEqual(parseInventoryReport({...report(),accounting:'physical_blocks'}),{ok:false,reason:'unsupported_scope'})
})

test('rejects oversize maps, examples and channel lists before rendering them',()=>{
  const tooManyChannels=Object.fromEntries(Array.from({length:201},(_,i)=>[i.toString(16).padStart(32,'0'),{files:0,bytes:0}]))
  assert.deepEqual(parseInventoryReport({...report(),by_producer_channel:tooManyChannels}),{ok:false,reason:'oversize'})
  const tooManyExamples=Array.from({length:51},(_,i)=>i.toString(16))
  assert.deepEqual(parseInventoryReport({...report(),job_associated_media:{count:1,examples:tooManyExamples}}),{ok:false,reason:'oversize'})
  assert.deepEqual(parseInventoryReport({...report(),duplicate_copies:{count:1,bytes:10,examples:tooManyExamples}}),{ok:false,reason:'oversize'})
  const tooManyClasses=Object.fromEntries(Array.from({length:33},(_,i)=>['class_'+i,{files:0,bytes:0}]))
  assert.deepEqual(parseInventoryReport({...report(),observed_by_class:tooManyClasses}),{ok:false,reason:'oversize'})
})

test('rejects byte counts that JavaScript cannot represent exactly',()=>{
  assert.deepEqual(parseInventoryReport({...report(),observed_logical:{files:5,bytes:Number.MAX_SAFE_INTEGER+1}}),{ok:false,reason:'unsafe_precision'})
})

test('rejects inconsistent totals and invalid channel identifiers',()=>{
  assert.deepEqual(parseInventoryReport({...report(),observed_logical:{files:5,bytes:46}}),{ok:false,reason:'malformed'})
  assert.deepEqual(parseInventoryReport({...report(),by_producer_channel:{[channel.toUpperCase()]:{files:2,bytes:20}}}),{ok:false,reason:'malformed'})
})

test('request fence rejects responses superseded by disable and re-enable',()=>{
  const fence=new InventoryRequestFence()
  const old=fence.begin(true)
  assert.equal(fence.accepts(old,true),true)
  fence.observe(false)
  fence.observe(true)
  assert.equal(fence.accepts(old,true),false)
  const current=fence.begin(true)
  assert.equal(fence.accepts(current,true),true)
  const newer=fence.begin(true)
  assert.equal(fence.accepts(current,true),false)
  assert.equal(fence.accepts(newer,true),true)
})
