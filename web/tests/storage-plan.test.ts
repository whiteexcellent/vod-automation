import {test} from 'node:test'
import assert from 'node:assert/strict'
import {storagePlan} from '../src/storage-plan.ts'
const m=1048576
test('media volume sums simultaneous allocations and includes the reserve once',()=>{
  assert.deepEqual(storagePlan(12*m,2*m,[4,1,2,3],1.5),{required:10*m,remaining:0,seconds:3})
  assert.equal(storagePlan(m,2*m,[0,0,0,0],0)?.remaining,-m)
  assert.equal(storagePlan(12*m-1,2*m,[4,1,2,3],0)?.remaining,-1)
})
test('missing or unsafe estimates do not become spare disk space or invented durations',()=>{
  for(const value of [undefined,NaN,Infinity,-1,1.3,Number.MAX_SAFE_INTEGER]){
    assert.equal(storagePlan(100,0,[0,value,0,0],1),null)
  }
  assert.equal(storagePlan(-1,0,[0,0,0,0],1),null)
  assert.equal(storagePlan(0,0,[5,0,0,0],0)?.seconds,null)
  assert.equal(storagePlan(0,0,[0,1,2,3],10)?.seconds,null)
})
