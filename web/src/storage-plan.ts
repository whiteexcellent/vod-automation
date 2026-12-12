// Estimate additional bytes on the media volume only. Never use this to
// authorize a write or count storage on another volume as available.
export function storagePlan(free:number,reserve:number,parts:(number|undefined)[],rate:number|undefined){
  if(![free,reserve].every(n=>Number.isSafeInteger(n)&&n>=0)||parts.length!==4)return null
  let required=0
  for(const part of parts){
    if(part===undefined||!Number.isSafeInteger(part)||part<0)return null
    required+=part*1048576
  }
  if(!Number.isSafeInteger(required)||!Number.isSafeInteger(required+reserve))return null
  const remaining=free-reserve-required
  const bytesPerSecond=Math.round((rate??0)*1048576)
  const seconds=bytesPerSecond>0&&bytesPerSecond<=1024*1048576&&parts[0]
    ?Math.ceil(parts[0]*1048576/bytesPerSecond):null
  return {required,remaining,seconds:seconds&&Number.isSafeInteger(seconds*1000)?seconds:null}
}
