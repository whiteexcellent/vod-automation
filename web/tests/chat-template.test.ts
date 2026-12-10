import {test} from 'node:test'
import assert from 'node:assert/strict'
import {defaultChatTemplate,validChatTemplate,encodeChatTemplate,decodeChatTemplate,panelOrigin,rowHeight} from '../src/chat-template.ts'
test('Go-compatible defaults at supported source dimensions',()=>{
  for(const [w,h] of [[64,64],[320,180],[1920,1080],[3840,2160],[8192,8192]]){
    const v=defaultChatTemplate(w,h);assert.ok(validChatTemplate(v));assert.deepEqual(decodeChatTemplate(encodeChatTemplate(v)),v)
    assert.equal(panelOrigin(v).left,w-v.x-v.width)
    assert.ok(v.height>=8+rowHeight(v.font_size)*v.max_lines)
  }
  assert.throws(()=>defaultChatTemplate(0,1080))
})
test('template rejects overflows, unknown keys, nonfinite values and injected colors',()=>{
  const v=defaultChatTemplate()
  for(const bad of [{...v,width:8193},{...v,font_color:'red;position:absolute'},{...v,max_lines:33},{...v,timestamp_offset_ms:86400001},{...v,height:4},{...v,x:NaN},{...v,evil:'path'},{...v,position:'center'}])assert.equal(validChatTemplate(bad),false)
  assert.throws(()=>decodeChatTemplate(JSON.stringify({kind:'vod-chat-template',version:2,template:v})))
  assert.throws(()=>decodeChatTemplate(' '.repeat(16385)))
})
test('bottom left panel and signed time offset roundtrip',()=>{
  const v={...defaultChatTemplate(320,180),position:'bottom_left' as const,background_color:'#11223300',timestamp_offset_ms:-500}
  assert.ok(validChatTemplate(v));assert.deepEqual(panelOrigin(v),{left:v.x,top:v.canvas_height-v.y-v.height});assert.deepEqual(decodeChatTemplate(encodeChatTemplate(v)),v)
})
test('legacy presets and optional font, spacing and bounded fades',()=>{
  const {font_family,row_spacing,fade_ms,...legacy}=defaultChatTemplate()
  assert.ok(validChatTemplate(legacy));assert.deepEqual(decodeChatTemplate(encodeChatTemplate(legacy)),legacy)
  const v={...defaultChatTemplate(),font_family:'Segoe UI' as const,row_spacing:2,fade_ms:200,max_lines:5}
  assert.ok(validChatTemplate(v));assert.deepEqual(decodeChatTemplate(encodeChatTemplate(v)),v)
  assert.equal(validChatTemplate({...v,font_family:'Arial,1'}),false)
  assert.equal(validChatTemplate({...v,fade_ms:1001}),false)
  assert.equal(validChatTemplate({...v,message_duration_ms:100}),false)
})
