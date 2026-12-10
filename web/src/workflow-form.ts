import type { Asset, JobState, YouTubeAccount } from './api'

export interface WorkflowDraft {
  channel: string; sourceID: string; title: string; start: string; end: string
  url: string; name: string; hls: boolean; account: string; template: string; thumb: string; kids: string
}

export interface WorkflowRequest {
  channel: string; source_id: string; source_title: string; start: string; end: string
  url: string; name: string; hls: boolean; authorized: true
  account_id?: string; title_template?: string; thumbnail_asset_id?: string; made_for_kids?: boolean
}

export interface AccountStatus {
  account: YouTubeAccount; status: string; busy: boolean; verified_at?: string | null
}

export const DEFAULT_WORKFLOW_TEMPLATE = '{source_title} | {date}'
export const blankWorkflowDraft = (): WorkflowDraft => ({ channel: '', sourceID: '', title: '', start: '', end: '', url: '', name: '', hls: false, account: '', template: DEFAULT_WORKFLOW_TEMPLATE, thumb: '', kids: '' })
const utf8Length = (s: string) => new TextEncoder().encode(s).length
const safeText = (s: string) => !/[\p{Cc}\p{Cs}]/u.test(s)
const localID = (s: string) => /^[a-f0-9]{32}$/.test(s)

// Browser-side syntax checks only. Core still enforces public IP/DNS, redirects,
// content and actual file policy at download time.
export function validWorkflowURL(raw: string, hls: boolean): boolean {
  try {
    const u = new URL(raw)
    return utf8Length(raw) <= 8192 && raw.startsWith('https://') && !/[?#\\\s]/u.test(raw) && !raw.slice(8).split('/')[0].includes('@') &&
      u.protocol === 'https:' && !!u.hostname && !u.username && !u.password && (!u.port || u.port === '443') &&
      !/%5c/i.test(u.pathname) && (hls ? /\.m3u8$/i.test(u.pathname) && !/(^|\.)kick\.com\.?$/i.test(u.hostname) : !/\.(m3u8|m3u|mpd)$/i.test(u.pathname))
  } catch { return false }
}

function localDateTime(raw: string): Date | null {
  const m = /^(\d{4})-(\d\d)-(\d\d)T(\d\d):(\d\d)(?::(\d\d)(?:\.(\d{1,3}))?)?$/.exec(raw)
  if (!m) return null
  const date = new Date(raw)
  // Date can silently normalize impossible dates and missing local DST times.
  if (!Number.isFinite(date.getTime()) || date.getFullYear() !== Number(m[1]) || date.getMonth() + 1 !== Number(m[2]) ||
      date.getDate() !== Number(m[3]) || date.getHours() !== Number(m[4]) || date.getMinutes() !== Number(m[5]) || date.getSeconds() !== Number(m[6] || 0)) return null
  return date
}

export function workflowTitle(template: string, sourceTitle: string, channel: string, start: Date): string | null {
  if (!Number.isFinite(start.getTime()) || utf8Length(template) > 512 || !safeText(template)) return null
  const source = template || DEFAULT_WORKFLOW_TEMPLATE
  const tokens = /\{(source_title|channel|date)\}/g
  if (/[{}]/.test(source.replace(tokens, ''))) return null
  const parts = new Intl.DateTimeFormat('en-CA', { timeZone: 'Europe/Istanbul', year: 'numeric', month: '2-digit', day: '2-digit' }).formatToParts(start)
  const part = (key: string) => parts.find(p => p.type === key)?.value || ''
  const values: Record<string, string> = { source_title: sourceTitle, channel, date: `${part('year')}-${part('month')}-${part('day')}` }
  const title = source.replace(tokens, (_, key: string) => values[key]).trim()
  return title && [...title].length <= 100 && safeText(title) && !/[<>]/.test(title) ? title : null
}

export type DraftResult = { ok: true; payload: WorkflowRequest; uploadTitle: string | null } | { ok: false; error: 'channel' | 'source' | 'time' | 'url' | 'name' | 'upload' | 'title' }

export function buildWorkflowRequest(draft: WorkflowDraft, now = Date.now()): DraftResult {
  const channel = draft.channel.trim().toLowerCase(), source_id = draft.sourceID.trim(), source_title = draft.title.trim()
  const url = draft.url.trim(), name = draft.name.trim()
  if (!/^[a-z0-9_][a-z0-9_-]{0,24}$/.test(channel)) return { ok: false, error: 'channel' }
  if (!/^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$/.test(source_id) || !source_title || utf8Length(source_title) > 512 || !safeText(source_title)) return { ok: false, error: 'source' }
  const start = localDateTime(draft.start), end = localDateTime(draft.end)
  if (!start || !end || start.getUTCFullYear() < 2000 || end.getTime() <= start.getTime() || end.getTime() - start.getTime() > 7 * 86400_000 || !Number.isFinite(now) || end.getTime() > now + 120_000) return { ok: false, error: 'time' }
  if (!validWorkflowURL(url, draft.hls)) return { ok: false, error: 'url' }
  if (!name || !safeText(name) || utf8Length(name) > 180 || /[\\/:*?"<>|]/.test(name) || !(draft.hls ? /\.ts$/i : /\.(mp4|mkv|mov|webm|ts)$/i).test(name)) return { ok: false, error: 'name' }
  const payload: WorkflowRequest = { channel, source_id, source_title, start: start.toISOString(), end: end.toISOString(), url, name, hls: draft.hls, authorized: true }
  if (!draft.account) return { ok: true, payload, uploadTitle: null }
  if (!localID(draft.account) || (draft.thumb && !localID(draft.thumb)) || !['yes', 'no'].includes(draft.kids)) return { ok: false, error: 'upload' }
  const uploadTitle = workflowTitle(draft.template, source_title, channel, start)
  if (!uploadTitle) return { ok: false, error: 'title' }
  return { ok: true, payload: { ...payload, account_id: draft.account, title_template: draft.template, thumbnail_asset_id: draft.thumb, made_for_kids: draft.kids === 'yes' }, uploadTitle }
}

export function connectedAccount(status: AccountStatus | null, selected: YouTubeAccount | undefined, now: number): boolean {
  const verified = Date.parse(status?.verified_at || '')
  return !!selected && !!status && status.account?.id === selected.id && status.account?.channel_id === selected.channel_id &&
    status.status === 'connected' && status.busy === false && Number.isFinite(verified) && Number.isFinite(now) && now >= verified && now - verified < 5 * 60_000
}

export function thumbnailEligible(asset: Asset): boolean {
  return localID(asset.id) && /^[a-f0-9]{64}$/.test(asset.sha256) && Number.isSafeInteger(asset.bytes) && asset.bytes > 0 && asset.bytes <= 2 * 1024 * 1024 && /\.(png|jpe?g)$/i.test(asset.name)
}

export function resumeAction(stage: 'download' | 'upload', state: JobState | undefined, canceled: boolean): 'space' | 'reconcile' | 'checkpoint' | null {
  if (canceled) return null
  if (state === 'waiting_space') return 'space'
  if (state === 'needs_review') return stage === 'download' ? 'reconcile' : 'checkpoint'
  return null
}
