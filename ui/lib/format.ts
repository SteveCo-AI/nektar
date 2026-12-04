export function fmtSats(n: number): string {
  return Math.round(n).toLocaleString('en-US')
}

export function fmtCompactSats(n: number): string {
  const sign = n < 0 ? '-' : ''
  const abs = Math.abs(n)
  if (abs < 10_000) return `${sign}${Math.round(abs).toLocaleString('en-US')}`
  if (abs < 1_000_000) return `${sign}${(abs / 1_000).toFixed(abs >= 100_000 ? 0 : 1)}K`
  if (abs < 1_000_000_000) return `${sign}${(abs / 1_000_000).toFixed(abs >= 100_000_000 ? 0 : 1)}M`
  return `${sign}${(abs / 1_000_000_000).toFixed(1)}B`
}

export function fmtBytes(n: number): string {
  if (!Number.isFinite(n) || n <= 0) return '0 B'
  if (n < 1024) return `${n} B`
  if (n < 1024 * 1024) return `${(n / 1024).toFixed(1)} KB`
  return `${(n / (1024 * 1024)).toFixed(2)} MB`
}

export function shortHost(u: string): string {
  return u.replace(/^https?:\/\//, '').replace(/\/.*$/, '')
}

export function shortHash(h: string, head = 10, tail = 6): string {
  if (!h || h.length <= head + tail + 1) return h
  return `${h.slice(0, head)}…${h.slice(-tail)}`
}

export function shortSha(h?: string): string {
  return h ? h.slice(0, 8) : ''
}

export function firstLine(s?: string, max = 140): string {
  if (!s) return ''
  const line = s.replace(/\s+/g, ' ').trim()
  return line.length > max ? `${line.slice(0, max - 1)}…` : line
}

export function prettyMemoryName(name: string): string {
  if (!name) return 'Untitled'
  return name
    .replace(/^code-/, '')
    .replace(/^capsules\//, '')
    .replace(/^imported\//, '')
    .replace(/[-_]+/g, ' ')
    .trim()
}

export function isInternalTopicId(t: string): boolean {
  const s = (t || '').toLowerCase()
  return (
    s.startsWith('tm_') ||
    s.startsWith('ls_') ||
    s.startsWith('dom_') ||
    s.startsWith('ont_') ||
    s.startsWith('feed_') ||
    s.startsWith('cluster:')
  )
}

export function decodeInline(b64?: string): string {
  if (!b64) return ''
  try {
    const bin = atob(b64)
    const bytes = new Uint8Array(bin.length)
    for (let i = 0; i < bin.length; i++) bytes[i] = bin.charCodeAt(i)
    return new TextDecoder().decode(bytes)
  } catch {
    return b64
  }
}

export function bytesToBase64(bytes: Uint8Array): string {
  let bin = ''
  const chunk = 0x8000
  for (let i = 0; i < bytes.length; i += chunk) {
    bin += String.fromCharCode(...bytes.subarray(i, i + chunk))
  }
  return btoa(bin)
}

function agoSec(sec: number): string {
  if (sec < 60) return `${Math.max(0, Math.floor(sec))}s`
  const m = Math.floor(sec / 60)
  if (m < 60) return `${m}m`
  const h = Math.floor(m / 60)
  if (h < 24) return `${h}h`
  return `${Math.floor(h / 24)}d`
}

export function agoMs(ms: number | null | undefined): string {
  if (!ms) return ''
  const sec = Math.max(0, Math.floor((Date.now() - ms) / 1000))
  return agoSec(sec)
}

export function agoUnix(unixSec: number | null | undefined): string {
  if (!unixSec) return ''
  return agoMs(unixSec * 1000)
}

export function sparklinePath(amounts: number[], w = 220, h = 44): { line: string; fill: string } {
  if (!amounts.length) return { line: '', fill: '' }
  const cum = amounts
    .slice()
    .reverse()
    .reduce<number[]>((acc, v, i) => [...acc, (acc[i - 1] ?? 0) + v], [])
  const max = Math.max(...cum, 1)
  const pts = cum.map(
    (v, i) => [cum.length === 1 ? w / 2 : (i / (cum.length - 1)) * w, h - 4 - (v / max) * (h - 10)] as const
  )
  const line = pts.map((p, i) => `${i ? 'L' : 'M'}${p[0].toFixed(1)},${p[1].toFixed(1)}`).join(' ')
  return { line, fill: `${line} L${w},${h} L0,${h} Z` }
}
