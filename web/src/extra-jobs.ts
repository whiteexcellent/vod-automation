export function validHLS(urlText: string, name: string, rate: number, authorized: boolean): boolean {
  try {
    const raw = urlText.trim()
    const url = new URL(raw)
    return authorized && url.protocol === 'https:' && !url.username && !url.password &&
      !raw.includes('?') && !raw.includes('#') && (!url.port || url.port === '443') &&
      !/(^|\.)kick\.com\.?$/i.test(url.hostname) && /\.m3u8$/i.test(url.pathname) &&
      /^[^\\/\u0000-\u001f]+\.ts$/i.test(name.trim()) && new TextEncoder().encode(name.trim()).length <= 180 &&
      Number.isFinite(rate) && rate >= 0 && rate <= 1024
  } catch { return false }
}

export function overlayRange(channel: string, start: string, end: string) {
  const slug = channel.trim().toLowerCase()
  const s = new Date(start), e = new Date(end)
  const duration = e.getTime() - s.getTime()
  if (!/^[a-z0-9_][a-z0-9_-]{0,24}$/.test(slug) ||
    !Number.isFinite(duration) || duration < 10 || duration > 99 * 3600_000) return null
  return { channel: slug, start: s.toISOString(), end: e.toISOString() }
}

export const validOverlayName = (name: string) =>
  name.trim().length > 0 && new TextEncoder().encode(name.trim()).length <= 180 &&
  !/[\\/\u0000-\u001f]/.test(name)
