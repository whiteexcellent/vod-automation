// Offline read-only proof of the seekable ZIP32 dialect emitted by the
// Windows portable builder. No extraction and no archive-controlled paths.
import { createHash } from 'node:crypto'
import { open, lstat, realpath } from 'node:fs/promises'
import { resolve } from 'node:path'
import { Readable } from 'node:stream'
import { createInflateRaw, crc32 } from 'node:zlib'

const cap = 2 * 1024 * 1024 * 1024
const must = (ok, message) => { if (!ok) throw Error('Windows ZIP: ' + message) }
const identity = (a,b) => ['dev','ino','size','mtimeMs','ctimeMs','nlink'].every(k => a[k] === b[k])
const normalized = p => process.platform === 'win32' ? p.toLowerCase() : p
const safe = p => typeof p === 'string' && p.length <= 512 && p.split('/').every(s =>
  /^[A-Za-z0-9_.-]+$/.test(s) && s !== '.' && s !== '..' && !s.endsWith('.') &&
  !/^(?:con|prn|aux|nul|com[1-9]|lpt[1-9])(?:\.|$)/i.test(s))

export async function verifyWindowsZip(archive, entries) {
  must(Array.isArray(entries) && entries.length > 0 && entries.length <= 10000, 'Invalid expected inventory')
  let prior = '', total = 0
  const seen = new Set()
  for (const e of entries) {
    must(safe(e.path) && e.path > prior && !seen.has(e.path.toLowerCase()) &&
      Number.isSafeInteger(e.bytes) && e.bytes > 0 && /^[a-f0-9]{64}$/.test(e.sha256), 'Invalid expected entry')
    prior = e.path; seen.add(e.path.toLowerCase()); total += e.bytes
    must(total <= cap, 'Expected payload exceeds byte cap')
  }
  const path = resolve(archive), before = await lstat(path)
  must(before.isFile() && !before.isSymbolicLink() && before.nlink === 1 && before.size >= 22 && before.size <= cap &&
    normalized(await realpath(path)) === normalized(path), 'Unsafe archive file')
  const fd = await open(path, 'r')
  try {
    must(identity(before, await fd.stat()), 'Archive changed at open')
    async function read(at, bytes) {
      must(Number.isSafeInteger(at) && at >= 0 && bytes >= 0 && at + bytes <= before.size && bytes <= 1024 * 1024,
        'Invalid record range')
      const result = Buffer.alloc(bytes)
      let offset = 0
      while (offset < bytes) {
        const r = await fd.read(result, offset, bytes-offset, at+offset)
        must(r.bytesRead > 0, 'Truncated record'); offset += r.bytesRead
      }
      return result
    }
    const end = await read(before.size-22,22)
    must(end.readUInt32LE(0) === 0x06054b50 && end.readUInt16LE(4) === 0 && end.readUInt16LE(6) === 0 &&
      end.readUInt16LE(8) === entries.length && end.readUInt16LE(10) === entries.length && end.readUInt16LE(20) === 0,
      'Invalid ZIP32 end record, disk/count or comment')
    const central = end.readUInt32LE(16), centralBytes = end.readUInt32LE(12)
    must(central > 0 && centralBytes > 0 && central+centralBytes === before.size-22, 'Invalid central directory boundary')
    let cd = central, local = 0
    for (const entry of entries) {
      const c = await read(cd,46)
      const flags = c.readUInt16LE(8), method = c.readUInt16LE(10), crc = c.readUInt32LE(16), packed = c.readUInt32LE(20)
      const size = c.readUInt32LE(24), nameBytes = c.readUInt16LE(28), attrs = c.readUInt32LE(38)
      const expectedName = Buffer.from(entry.path)
      must(c.readUInt32LE(0) === 0x02014b50 && (flags === 0 || flags === 0x800) && (method === 0 || method === 8) &&
        size === entry.bytes && packed > 0 && (method !== 0 || packed === size) && nameBytes === expectedName.length &&
        c.readUInt16LE(30) === 0 && c.readUInt16LE(32) === 0 && c.readUInt16LE(34) === 0 &&
        c.readUInt32LE(42) === local && !(attrs & 0x410) &&
        ((attrs >>> 28) === 0 || (attrs >>> 28) === 8), 'Unsupported central entry or nonregular payload: ' + entry.path)
      must(cd+46+nameBytes <= central+centralBytes && (await read(cd+46,nameBytes)).equals(expectedName),
        'Unexpected central path/order: ' + entry.path)
      cd += 46+nameBytes
      const h = await read(local,30)
      must(h.readUInt32LE(0) === 0x04034b50 && h.readUInt16LE(4) === c.readUInt16LE(6) &&
        h.readUInt16LE(6) === flags && h.readUInt16LE(8) === method && h.readUInt32LE(10) === c.readUInt32LE(12) &&
        h.readUInt32LE(14) === crc && h.readUInt32LE(18) === packed && h.readUInt32LE(22) === size &&
        h.readUInt16LE(26) === nameBytes && h.readUInt16LE(28) === 0 &&
        (await read(local+30,nameBytes)).equals(expectedName), 'Local/central entry differs: ' + entry.path)
      const start = local+30+nameBytes
      local = start+packed
      must(local <= central, 'Payload overlaps central directory')
      let packedRead = 0
      const source = Readable.from((async function* () {
        while (packedRead < packed) {
          const chunk = await read(start+packedRead,Math.min(64*1024,packed-packedRead))
          packedRead += chunk.length
          yield chunk
        }
      })(),{objectMode:false})
      const decoder = method === 8 ? createInflateRaw() : null
      if (decoder) { source.on('error', error => decoder.destroy(error)); source.pipe(decoder) }
      const digest = createHash('sha256')
      let bytes = 0, actualCrc = 0
      try {
        for await (const chunk of decoder ?? source) {
          bytes += chunk.length
          must(bytes <= size, 'Decompressed entry exceeds expected size: ' + entry.path)
          digest.update(chunk); actualCrc = crc32(chunk,actualCrc)
        }
        must(bytes === size && actualCrc === crc && digest.digest('hex') === entry.sha256 &&
          packedRead === packed && (!decoder || decoder.bytesWritten === packed), 'ZIP payload mismatch: ' + entry.path)
      } finally { if (!source.readableEnded) source.destroy(); decoder?.destroy() }
    }
    must(cd === central+centralBytes && local === central, 'Extra records, gaps or trailing payload')
    must(identity(before,await fd.stat()) && identity(before,await lstat(path)), 'Archive changed during verification')
    return { files:entries.length, payloadBytes:total, status:'zip32-payload-verified', releaseStatus:'HOLD' }
  } finally { await fd.close() }
}

// Format-only sanity check: NSIS uses a PE executable (often x86 even for
// an amd64 payload). This does not inspect installer contents, Authenticode,
// embedded uninstaller, execution behavior or licensing.
export async function verifyWindowsInstallerHeader(archive) {
  const path=resolve(archive),before=await lstat(path)
  must(before.isFile() && !before.isSymbolicLink() && before.nlink===1 && before.size>=64 && before.size<=cap &&
    normalized(await realpath(path))===normalized(path),'Unsafe installer file')
  const fd=await open(path,'r')
  try {
    must(identity(before,await fd.stat()),'Installer changed at open')
    async function read(at,n) {
      must(at>=0 && n>0 && n<=1024*1024 && at+n<=before.size,'Installer header exceeds file boundary')
      const bytes=Buffer.alloc(n);let count=0
      while(count<n){const r=await fd.read(bytes,count,n-count,at+count);must(r.bytesRead>0,'Truncated installer header');count+=r.bytesRead}
      return bytes
    }
    const dos=await read(0,64),offset=dos.readUInt32LE(60)
    must(dos.readUInt16LE(0)===0x5a4d && offset>=64 && offset<=1024*1024,'Invalid DOS/PE installer header')
    const coff=await read(offset,24),machine=coff.readUInt16LE(4),sections=coff.readUInt16LE(6),optionalBytes=coff.readUInt16LE(20)
    const characteristics=coff.readUInt16LE(22)
    must(coff.readUInt32LE(0)===0x4550 && [0x14c,0x8664].includes(machine) && sections>=1 && sections<=96 &&
      (characteristics&2)!==0 && (characteristics&0x2000)===0 && optionalBytes>=(machine===0x14c?96:112),
      'Invalid executable PE installer identity')
    const optional=await read(offset+24,optionalBytes)
    must(optional.readUInt16LE(0)===(machine===0x14c?0x10b:0x20b),'Installer PE machine/optional-header mismatch')
    const tableOffset=offset+24+optionalBytes,table=await read(tableOffset,sections*40)
    const headerEnd=tableOffset+sections*40
    for(let i=0;i<sections;i++){
      const size=table.readUInt32LE(i*40+16),start=table.readUInt32LE(i*40+20)
      must(size===0 || (start>=headerEnd && start+size<=before.size),'Installer PE section outside file')
    }
    must(identity(before,await fd.stat()) && identity(before,await lstat(path)),'Installer changed during verification')
    return {status:'pe-header-verified-only',machine:machine===0x14c?'x86':'amd64'}
  } finally {await fd.close()}
}
