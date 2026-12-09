import type { MemoryDeepLinkAction, PlaygroundTab, StageLens } from './types.ts'

export type AppRoute =
  | {
      kind: 'memory'
      shard: string
      seq?: number
      rev?: string
      receipt?: string
      cite?: number
      quote?: string
      action?: MemoryDeepLinkAction
      fromRev?: number
      toRev?: number
    }
  | { kind: 'verify'; token?: string }
  | { kind: 'playground'; tab?: PlaygroundTab; memory?: string }
  | { kind: 'market'; shard?: string }
  | { kind: 'metrics' }
  | { kind: 'memories' }

export type MemoryHrefOptions = {
  origin?: string
  shard: string
  seq?: number
  rev?: string
  receipt?: string
  cite?: number
  quote?: string
  action?: MemoryDeepLinkAction
  fromRev?: number
  toRev?: number
}

export type MemoryTextSegment =
  | { kind: 'text'; text: string }
  | { kind: 'link'; text: string; shard: string; seq?: number }

const VALID_PG_TABS = new Set<PlaygroundTab>(['chat', 'docks', 'wire', 'tools'])
const VALID_ACTIONS = new Set<MemoryDeepLinkAction>(['edit', 'diff', 'test'])

function decodeSegment(seg: string): string {
  try {
    return decodeURIComponent(seg)
  } catch {
    return seg
  }
}

function escapeShardPath(shard: string): string {
  return shard
    .trim()
    .replace(/^\/+|\/+$/g, '')
    .split('/')
    .filter(Boolean)
    .map((s) => encodeURIComponent(s))
    .join('/')
}

function parsePositiveInt(raw: string | null): number | undefined {
  if (!raw) return undefined
  if (!/^\d+$/.test(raw.trim())) return undefined
  const n = Number.parseInt(raw.trim(), 10)
  return Number.isSafeInteger(n) && n > 0 ? n : undefined
}

/**
 * Parses browser location (`pathname`, `search`, `hash`) into a typed Nektar SPA route.
 * Preserves full backwards compatibility with legacy `#nektarr1.<token>` / `#nektarx1.<token>` hashes.
 */
export function parseAppRoute(pathname: string, search = '', hash = ''): AppRoute {
  const cleanHash = decodeSegment((hash || '').replace(/^#/, '').trim())
  if (cleanHash.startsWith('nektarr1.') || cleanHash.startsWith('nektarx1.')) {
    return { kind: 'verify', token: cleanHash }
  }

  const p = (pathname || '/').replace(/\/+$/, '') || '/'
  const qs = new URLSearchParams(search || '')

  if (p === '/m' || p.startsWith('/m/')) {
    const rest = p.slice(2).replace(/^\/+/, '')
    const parts = rest ? rest.split('/').filter(Boolean).map(decodeSegment) : []
    if (parts.length === 0) return { kind: 'memories' }

    let shard = ''
    let seq: number | undefined
    const last = parts[parts.length - 1]
    if (parts.length >= 2 && /^\d+$/.test(last)) {
      const parsed = Number.parseInt(last, 10)
      if (Number.isSafeInteger(parsed) && parsed > 0) {
        seq = parsed
        shard = parts.slice(0, -1).join('/')
      }
    }
    if (!shard) {
      shard = parts.join('/')
    }

    const rawAction = (qs.get('action') || '').trim().toLowerCase() as MemoryDeepLinkAction
    const action = VALID_ACTIONS.has(rawAction) ? rawAction : undefined
    const receipt = (qs.get('receipt') || '').trim() || undefined
    const rev = (qs.get('rev') || '').trim() || undefined
    const quote = (qs.get('quote') || '').trim() || undefined
    const cite = parsePositiveInt(qs.get('cite'))
    const fromRev = parsePositiveInt(qs.get('from'))
    const toRev = parsePositiveInt(qs.get('to'))

    if (action === 'test') {
      return { kind: 'playground', tab: 'chat', memory: shard }
    }

    return {
      kind: 'memory',
      shard,
      seq,
      rev,
      receipt,
      cite,
      quote,
      action,
      fromRev,
      toRev
    }
  }

  if (p === '/verify' || p.startsWith('/verify/')) {
    const tok = decodeSegment(p.slice('/verify'.length).replace(/^\/+/, '').trim())
    return { kind: 'verify', token: tok || undefined }
  }

  if (p === '/playground') {
    const rawTab = (qs.get('tab') || '').trim().toLowerCase() as PlaygroundTab
    const tab = VALID_PG_TABS.has(rawTab) ? rawTab : undefined
    const memory = (qs.get('memory') || '').trim() || undefined
    return { kind: 'playground', tab, memory }
  }

  if (p === '/market') {
    const shard = (qs.get('shard') || '').trim() || undefined
    return { kind: 'market', shard }
  }

  if (p === '/telemetry') {
    return { kind: 'metrics' }
  }

  return { kind: 'memories' }
}

/**
 * Builds a canonical Nektar Memory Hyperlink (`/m/<shard>/<seq>` + optional query params).
 */
export function buildMemoryHref(opts: MemoryHrefOptions): string {
  const escShard = escapeShardPath(opts.shard)
  if (!escShard) return '/'
  const prefix = (opts.origin || '').trim().replace(/\/+$/, '')
  let path = `${prefix}/m/${escShard}`
  if (opts.seq && opts.seq > 0) {
    path += `/${opts.seq}`
  }
  const qs = new URLSearchParams()
  if (opts.receipt) qs.set('receipt', opts.receipt)
  if (opts.cite && opts.cite > 0) qs.set('cite', String(opts.cite))
  if (opts.rev) qs.set('rev', opts.rev)
  if (opts.quote) qs.set('quote', opts.quote)
  if (opts.action) qs.set('action', opts.action)
  if (opts.fromRev && opts.fromRev > 0) qs.set('from', String(opts.fromRev))
  if (opts.toRev && opts.toRev > 0) qs.set('to', String(opts.toRev))
  const q = qs.toString()
  return q ? `${path}?${q}` : path
}

export function buildLensHref(lens: StageLens, extra?: { playgroundTab?: PlaygroundTab; verifyToken?: string }): string {
  if (lens === 'playground') {
    return extra?.playgroundTab && extra.playgroundTab !== 'chat'
      ? `/playground?tab=${encodeURIComponent(extra.playgroundTab)}`
      : '/playground'
  }
  if (lens === 'verify') {
    return extra?.verifyToken ? `/verify/${encodeURIComponent(extra.verifyToken)}` : '/verify'
  }
  if (lens === 'market') return '/market'
  if (lens === 'metrics') return '/telemetry'
  return '/'
}

const WIKI_AND_LINK_RE =
  /\[\[([a-zA-Z0-9._/-]+)(?:#(\d+))?(?:\|([^\]]+))?\]\]|(?:https?:\/\/(?:127\.0\.0\.1|localhost)(?::\d+)?)?(\/m\/([a-zA-Z0-9._/%-]+?)(?:\/(\d+))?)(?=[)\s.,;!?]|$)/g

/**
 * Parses wiki-style memory references (`[[shard#seq]]`, `[[shard#seq|label]]`, `[[shard]]`)
 * and inline `/m/<shard>/<seq>` hyperlinks into safe structured segments (never rendered via {@html}).
 */
export function parseWikiMemoryLinks(text: string): MemoryTextSegment[] {
  if (!text) return []
  const out: MemoryTextSegment[] = []
  let lastIdx = 0
  WIKI_AND_LINK_RE.lastIndex = 0
  let m: RegExpExecArray | null
  while ((m = WIKI_AND_LINK_RE.exec(text)) !== null) {
    if (m.index > lastIdx) {
      out.push({ kind: 'text', text: text.slice(lastIdx, m.index) })
    }
    if (m[1]) {
      const shard = m[1].trim()
      const seq = m[2] ? parsePositiveInt(m[2]) : undefined
      const label = (m[3] || (seq ? `${shard}#${seq}` : shard)).trim()
      out.push({ kind: 'link', text: label, shard, seq })
    } else if (m[5]) {
      const rawShard = m[5].split('/').map(decodeSegment).join('/')
      const seq = m[6] ? parsePositiveInt(m[6]) : undefined
      out.push({
        kind: 'link',
        text: seq ? `${rawShard}#${seq}` : rawShard,
        shard: rawShard,
        seq
      })
    }
    lastIdx = m.index + m[0].length
  }
  if (lastIdx < text.length) {
    out.push({ kind: 'text', text: text.slice(lastIdx) })
  }
  return out
}

/**
 * Splits a plain text segment so the first case-insensitive match of `quote` can be highlighted in `<mark>`.
 */
export function splitHighlightedSegments(
  text: string,
  quote?: string
): Array<{ text: string; highlight: boolean }> {
  if (!text) return []
  const q = (quote || '').trim()
  if (!q || q.length < 2) return [{ text, highlight: false }]
  const idx = text.toLowerCase().indexOf(q.toLowerCase())
  if (idx < 0) return [{ text, highlight: false }]
  const out: Array<{ text: string; highlight: boolean }> = []
  if (idx > 0) out.push({ text: text.slice(0, idx), highlight: false })
  out.push({ text: text.slice(idx, idx + q.length), highlight: true })
  if (idx + q.length < text.length) out.push({ text: text.slice(idx + q.length), highlight: false })
  return out
}
