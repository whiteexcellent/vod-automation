import {test} from 'node:test'
import assert from 'node:assert/strict'
import {measuredOffsets,mainStreams,qualitySources,encodingDecision} from '../src/quality-report.ts'
import type {MediaInfo,ExportResult} from '../src/api.ts'
const input:MediaInfo={format:'mov',durationSeconds:5,sizeBytes:12,streams:[
 {type:'video',codec:'mjpeg',attachedPicture:true},
 {type:'video',codec:'hevc',startSeconds:1,durationSeconds:4},
 {type:'audio',codec:'aac',startSeconds:1.125,durationSeconds:3.75}
]}
test('quality report measures primary stream offsets without confusing cover artwork',()=>{
 assert.equal(mainStreams(input).video?.codec,'hevc')
 assert.deepEqual(measuredOffsets(input),{start:.125,end:-.125})
 assert.equal(measuredOffsets({...input,streams:[{type:'video',codec:'av1'}]}),null)
 assert.deepEqual(measuredOffsets({...input,streams:input.streams.map(s=>({...s,durationSeconds:undefined}))}),{start:.125})
})
test('reports support both composition and ordinary export inputs without claiming unknown decisions',()=>{
 const quality:ExportResult['quality']={output:input,reencoded:true,inputs:[{assetId:'id',kind:'video',info:input},input]}
 assert.equal(qualitySources(quality).length,2)
 assert.equal(encodingDecision('multitrack_export',quality),'cpu-composition')
 assert.equal(encodingDecision('media_export',{...quality,reencoded:false}),'copy')
 assert.equal(encodingDecision('media_export'),'unknown')
 assert.equal(qualitySources({output:input,reencoded:true,input}).length,1)
})
