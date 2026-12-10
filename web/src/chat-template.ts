export const positions = ['top_left','top_right','bottom_left','bottom_right'] as const
export const fonts = ['Arial','Segoe UI','Tahoma','Verdana','DejaVu Sans','Noto Sans'] as const
export type ChatTemplate = {
  canvas_width:number; canvas_height:number; x:number; y:number; width:number; height:number
  position:typeof positions[number]; font_size:number; font_color:string; background_color:string
  max_lines:number; message_duration_ms:number; timestamp_offset_ms:number
  font_family?:typeof fonts[number]; row_spacing?:number; fade_ms?:number
}
const keys = ['canvas_width','canvas_height','x','y','width','height','position','font_size','font_color','background_color','max_lines','message_duration_ms','timestamp_offset_ms']
const optionalKeys = ['font_family','row_spacing','fade_ms']
const integer=(v:unknown,min:number,max:number)=>typeof v==='number'&&Number.isInteger(v)&&v>=min&&v<=max
export const rowHeight=(font:number)=>Math.floor((3*font+1)/2)+4
export function defaultChatTemplate(w=1920,h=1080):ChatTemplate{
  if(!integer(w,64,8192)||!integer(h,64,8192))throw new Error('Invalid canvas dimensions')
  const margin=Math.min(24,Math.floor(Math.min(w,h)/32)),font=Math.max(8,Math.min(36,Math.floor(h/40)))
  const height=Math.min(h-2*margin,Math.max(rowHeight(font)+8,Math.floor(h*45/100)))
  return {canvas_width:w,canvas_height:h,x:margin,y:margin,width:Math.min(w-2*margin,Math.max(64,Math.floor(w*32/100))),height,position:'top_right',font_size:font,font_color:'#FFFFFF',background_color:'#101018C0',max_lines:Math.min(10,Math.floor((height-8)/rowHeight(font))),message_duration_ms:6000,timestamp_offset_ms:0,font_family:'Arial',row_spacing:0,fade_ms:0}
}
export function validChatTemplate(value:unknown):value is ChatTemplate{
  if(!value||typeof value!=='object'||Array.isArray(value))return false
  const v=value as ChatTemplate
  return Object.keys(v).every(k=>keys.includes(k)||optionalKeys.includes(k))&&keys.every(k=>Object.hasOwn(v,k))&&
    integer(v.canvas_width,64,8192)&&integer(v.canvas_height,64,8192)&&
    integer(v.width,1,v.canvas_width)&&integer(v.height,1,v.canvas_height)&&
    integer(v.x,0,v.canvas_width-v.width)&&integer(v.y,0,v.canvas_height-v.height)&&
    positions.includes(v.position)&&integer(v.font_size,8,256)&&integer(v.max_lines,1,32)&&
    (v.font_family===undefined||fonts.includes(v.font_family))&&
    (v.row_spacing===undefined||integer(v.row_spacing,0,64))&&
    (v.fade_ms===undefined||integer(v.fade_ms,0,Math.min(1000,Math.floor(v.message_duration_ms/2))))&&
    v.width>=8+v.font_size&&v.height>=8+(rowHeight(v.font_size)+(v.row_spacing??0))*v.max_lines&&
    typeof v.font_color==='string'&&/^#[0-9a-f]{6}([0-9a-f]{2})?$/i.test(v.font_color)&&
    typeof v.background_color==='string'&&/^#[0-9a-f]{6}([0-9a-f]{2})?$/i.test(v.background_color)&&
    integer(v.message_duration_ms,100,60000)&&integer(v.timestamp_offset_ms,-86400000,86400000)
}
export function encodeChatTemplate(v:ChatTemplate):string{
  if(!validChatTemplate(v))throw new Error('Invalid chat template')
  return JSON.stringify({kind:'vod-chat-template',version:1,template:v},null,2)
}
export function decodeChatTemplate(raw:string):ChatTemplate{
  if(new TextEncoder().encode(raw).length>16384)throw new Error('Template exceeds 16 KiB')
  const v=JSON.parse(raw)
  if(!v||typeof v!=='object'||Array.isArray(v)||Object.keys(v).length!==3||
    v.kind!=='vod-chat-template'||v.version!==1||!validChatTemplate(v.template))throw new Error('Invalid chat template')
  return v.template
}
export function panelOrigin(v:ChatTemplate){
  return {left:v.position.endsWith('right')?v.canvas_width-v.x-v.width:v.x,top:v.position.startsWith('bottom')?v.canvas_height-v.y-v.height:v.y}
}
