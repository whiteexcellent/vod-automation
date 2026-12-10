// Keep timezone offsets at the API boundary. Browsers edit wall-clock time.
export function localInput(instant?: string): string {
  if (!instant) return ''
  const date = new Date(instant)
  const wall = new Date(date.getTime() - date.getTimezoneOffset() * 60_000)
  return wall.toISOString().slice(0, -1).replace(/(:00)?\.000$/, '').replace(/(\.\d*?[1-9])0+$/, '$1')
}

export function scheduledInstant(local: string, original?: string): string | null {
  if (!local) return null
  if (original && local === localInput(original)) return original
  const date = new Date(local)
  if (!Number.isFinite(date.getTime()) || date.getTime() < 0) throw new RangeError('Invalid local date')
  const iso = date.toISOString()
  if (localInput(iso).slice(0, 16) !== local.slice(0, 16)) throw new RangeError('Invalid local time')
  return iso
}
