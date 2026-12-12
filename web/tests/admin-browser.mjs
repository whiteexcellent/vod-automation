// Invoked only by TestAdminSupportBrowser. Use a private debugging pipe,
// temporary browser profile and a synthetic one-process login.
import assert from 'node:assert/strict'
import {spawn} from 'node:child_process'
import {once} from 'node:events'
import {existsSync} from 'node:fs'
import {mkdir, readFile} from 'node:fs/promises'
import {join} from 'node:path'
import {setTimeout as delay} from 'node:timers/promises'

let input = ''
for await (const chunk of process.stdin) input += chunk
const [origin, credential, work] = JSON.parse(input)
assert.match(origin, /^http:\/\/127\.0\.0\.1:\d+$/)
const exe = process.env.STUDIO_SMOKE_BROWSER || [
  'C:/Program Files/Google/Chrome/Application/chrome.exe',
  'C:/Program Files (x86)/Microsoft/Edge/Application/msedge.exe',
  '/usr/bin/chromium', '/usr/bin/google-chrome'
].find(existsSync)
assert(exe, 'Chromium required')
const downloads = join(work, 'downloads')
await mkdir(downloads)
const browser = spawn(exe, [
  '--headless=new', '--disable-background-networking', '--disable-component-update',
  '--disable-extensions', '--disable-sync', '--no-first-run', '--no-default-browser-check',
  '--remote-debugging-pipe', '--user-data-dir=' + join(work, 'browser'), 'about:blank'
], {windowsHide:true, stdio:['ignore','ignore','ignore','pipe','pipe']})
const pending = new Map()
let seq = 0, buffer = '', sessionId, exceptions = 0, healthResponses = 0
browser.stdio[4].setEncoding('utf8')
browser.stdio[4].on('data', chunk => {
  buffer += chunk
  const messages = buffer.split('\0')
  buffer = messages.pop()
  for (const msg of messages) {
    const data = JSON.parse(msg)
    if (data.method === 'Runtime.exceptionThrown') exceptions++
    if (data.method === 'Network.responseReceived' && data.params.response.url===origin+'/api/v1/health' && data.params.response.status===200) healthResponses++
    const cb = pending.get(data.id)
    if (cb) {pending.delete(data.id); cb(data)}
  }
})
function send(method, params = {}) {
  return new Promise((resolve,reject) => {
    const id = ++seq
    const timer = setTimeout(() => {pending.delete(id); reject(Error('Timeout '+method))}, 8000)
    pending.set(id, data => {
      clearTimeout(timer)
      if (data.error) reject(Error('Command failed '+method))
      else resolve(data.result)
    })
    browser.stdio[3].write(JSON.stringify({id,method,params,sessionId})+'\0')
  })
}
async function evaluate(expression) {
  const r = await send('Runtime.evaluate',{expression,returnByValue:true})
  if (r.exceptionDetails) throw Error('Page evaluation failed')
  return r.result.value
}
async function waitFor(fn,label,timeout=12000) {
  const end = Date.now()+timeout
  while (Date.now()<end) {
    const result = await fn()
    if (result) return result
    await delay(80)
  }
  throw Error('Timed out waiting for '+label+' at '+await evaluate("document.querySelector('h1')?.textContent")+' exceptions '+exceptions)
}
const wait = (expr,label) => waitFor(()=>evaluate(expr),label)
const click = text => wait("Array.from(document.querySelectorAll('button')).some(b=>b.textContent.trim()==="+JSON.stringify(text)+"&&!b.disabled&&b.getClientRects().length&&(b.click(),true))",text)
const panel = "document.querySelector('.support-report')"
async function preview() {
  await wait(panel+"?.querySelector('fieldset')?.disabled===false",'authenticated diagnostics')
  await evaluate(panel+".querySelector('input').click()")
  assert(await evaluate(panel+".querySelector('button').disabled"),'consent is mandatory')
  await evaluate(panel+".querySelector(':scope > label input').click()")
  await click('Preview JSON report')
  return wait(panel+"?.querySelector('pre')?.textContent",'report preview')
}
try {
  const {targetInfos} = await send('Target.getTargets')
  const targetId = targetInfos.find(t=>t.type==='page').targetId
  await send('Browser.setDownloadBehavior',{behavior:'allow',downloadPath:downloads})
  ;({sessionId} = await send('Target.attachToTarget',{targetId,flatten:true}))
  await send('Runtime.enable')
  await send('Network.enable')
  await send('Page.navigate',{url:origin})
  await wait("!!document.querySelector('input[type=password]')",'locked workspace')
  assert(!await evaluate('!!'+panel))
  await click('EN')
  await evaluate("document.querySelector('input[type=password]').value="+JSON.stringify(credential))
  await click('Sign in')
  await click('Setup guide')
  const text = await preview()
  assert(JSON.parse(text) && !text.includes(credential))
  const seen=healthResponses
  await waitFor(()=>healthResponses>seen,'same-session health refresh',32000)
  await delay(500)
  assert(await evaluate(panel+"?.querySelector('pre')?.textContent")===text,'same-session refresh discarded the reviewed report')
  await click('Save reviewed JSON')
  const saved = await waitFor(()=>readFile(join(downloads,'support-report.json')).catch(()=>null),'download')
  assert(saved.equals(Buffer.from(text)),'download and preview differ')
  await evaluate(panel+".querySelector(':scope > label input').click()")
  await click('Preview JSON report')
  await wait(panel+"?.querySelector('pre')?.textContent",'second preview')
  await click('Sign out')
  await wait("!!document.querySelector('input[type=password]')",'sign out')
  assert(!await evaluate('!!'+panel))
  assert.equal(exceptions,0)
} finally {
  const exited = once(browser,'exit')
  sessionId = undefined
  if (browser.exitCode===null) {
    await send('Browser.close').catch(()=>browser.kill())
    const timer = setTimeout(()=>browser.kill(),3000)
    await exited
    clearTimeout(timer)
  }
}
