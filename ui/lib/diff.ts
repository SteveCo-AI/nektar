import type { DiffLine } from './types'

interface DiffSpan {
  text: string
  changed: boolean
}

interface EnrichedDiffLine {
  op: ' ' | '+' | '-'
  text: string
  spans: DiffSpan[]
}

interface InlineDiffToken {
  kind: 'eq' | 'del' | 'add'
  text: string
}

interface DiffSummary {
  addedChars: number
  removedChars: number
  label: string
}

export function computeClientDiff(prevText: string, nextText: string): DiffLine[] {
  const splitUnits = (input: string): string[] => {
    const clean = input.trim()
    if (!clean) return []
    if (clean.includes('\n')) return clean.split('\n')
    const parts = clean.split(/(?<=[.;])\s+/).filter(Boolean)
    return parts.length > 1 ? parts : [clean]
  }
  const a = splitUnits(prevText)
  const b = splitUnits(nextText)
  if (a.length === 0) return b.map((text) => ({ op: '+', text }))
  if (b.length === 0) return a.map((text) => ({ op: '-', text }))

  const m = a.length
  const n = b.length
  const dp: number[][] = Array.from({ length: m + 1 }, () => Array(n + 1).fill(0))
  for (let i = m - 1; i >= 0; i--) {
    for (let j = n - 1; j >= 0; j--) {
      dp[i][j] = a[i] === b[j] ? dp[i + 1][j + 1] + 1 : Math.max(dp[i + 1][j], dp[i][j + 1])
    }
  }
  const out: DiffLine[] = []
  let i = 0
  let j = 0
  while (i < m && j < n) {
    if (a[i] === b[j]) {
      out.push({ op: ' ', text: a[i] })
      i++
      j++
    } else if (dp[i + 1][j] >= dp[i][j + 1]) {
      out.push({ op: '-', text: a[i] })
      i++
    } else {
      out.push({ op: '+', text: b[j] })
      j++
    }
  }
  while (i < m) out.push({ op: '-', text: a[i++] })
  while (j < n) out.push({ op: '+', text: b[j++] })
  return out
}

function pushToken(out: InlineDiffToken[], kind: InlineDiffToken['kind'], text: string) {
  if (!text) return
  const prev = out[out.length - 1]
  if (prev && prev.kind === kind) {
    prev.text += text
  } else {
    out.push({ kind, text })
  }
}

function lcsSeq(a: string[], b: string[]): InlineDiffToken[] {
  const m = a.length
  const n = b.length
  if (m === 0) return n > 0 ? [{ kind: 'add', text: b.join('') }] : []
  if (n === 0) return [{ kind: 'del', text: a.join('') }]
  // Guard quadratic memory on extremely long lines
  if (m * n > 90000) {
    return [
      { kind: 'del', text: a.join('') },
      { kind: 'add', text: b.join('') }
    ]
  }
  const dp: number[][] = Array.from({ length: m + 1 }, () => Array(n + 1).fill(0))
  for (let i = m - 1; i >= 0; i--) {
    for (let j = n - 1; j >= 0; j--) {
      dp[i][j] = a[i] === b[j] ? dp[i + 1][j + 1] + 1 : Math.max(dp[i + 1][j], dp[i][j + 1])
    }
  }
  const out: InlineDiffToken[] = []
  let i = 0
  let j = 0
  while (i < m && j < n) {
    if (a[i] === b[j]) {
      pushToken(out, 'eq', a[i])
      i++
      j++
    } else if (dp[i + 1][j] >= dp[i][j + 1]) {
      pushToken(out, 'del', a[i])
      i++
    } else {
      pushToken(out, 'add', b[j])
      j++
    }
  }
  while (i < m) pushToken(out, 'del', a[i++])
  while (j < n) pushToken(out, 'add', b[j++])
  return out
}

function charDiff(a: string, b: string): InlineDiffToken[] {
  if (a === b) return a ? [{ kind: 'eq', text: a }] : []
  let p = 0
  const maxP = Math.min(a.length, b.length)
  while (p < maxP && a.charCodeAt(p) === b.charCodeAt(p)) p++
  let s = 0
  const maxS = Math.min(a.length - p, b.length - p)
  while (s < maxS && a.charCodeAt(a.length - 1 - s) === b.charCodeAt(b.length - 1 - s)) s++

  const out: InlineDiffToken[] = []
  if (p > 0) pushToken(out, 'eq', a.slice(0, p))
  const midA = a.slice(p, a.length - s)
  const midB = b.slice(p, b.length - s)
  if (midA.length > 0 && midB.length > 0 && midA.length * midB.length <= 16000) {
    for (const t of lcsSeq([...midA], [...midB])) pushToken(out, t.kind, t.text)
  } else {
    if (midA) pushToken(out, 'del', midA)
    if (midB) pushToken(out, 'add', midB)
  }
  if (s > 0) pushToken(out, 'eq', a.slice(a.length - s))
  return out
}

/**
 * Computes a surgical word + character inline diff between two strings.
 * Exact common prefixes/suffixes are isolated first, then word-token LCS runs on the middle,
 * and adjacent replaced tokens are refined down to the exact changed characters.
 */
function computePreciseInlineDiff(oldText: string, newText: string): InlineDiffToken[] {
  if (oldText === newText) return oldText ? [{ kind: 'eq', text: oldText }] : []
  if (!oldText) return newText ? [{ kind: 'add', text: newText }] : []
  if (!newText) return [{ kind: 'del', text: oldText }]

  let p = 0
  const maxP = Math.min(oldText.length, newText.length)
  while (p < maxP && oldText.charCodeAt(p) === newText.charCodeAt(p)) p++
  let s = 0
  const maxS = Math.min(oldText.length - p, newText.length - p)
  while (s < maxS && oldText.charCodeAt(oldText.length - 1 - s) === newText.charCodeAt(newText.length - 1 - s)) s++

  const midA = oldText.slice(p, oldText.length - s)
  const midB = newText.slice(p, newText.length - s)

  const out: InlineDiffToken[] = []
  if (p > 0) pushToken(out, 'eq', oldText.slice(0, p))

  if (midA && midB) {
    const tokRe = /[A-Za-z0-9_]+|\s+|[^\w\s]/g
    const toksA = midA.match(tokRe) ?? [midA]
    const toksB = midB.match(tokRe) ?? [midB]
    const wordDiff = lcsSeq(toksA, toksB)
    for (let k = 0; k < wordDiff.length; k++) {
      const cur = wordDiff[k]
      const nxt = wordDiff[k + 1]
      if (cur.kind === 'del' && nxt && nxt.kind === 'add') {
        for (const ct of charDiff(cur.text, nxt.text)) pushToken(out, ct.kind, ct.text)
        k++
      } else if (cur.kind === 'add' && nxt && nxt.kind === 'del') {
        for (const ct of charDiff(nxt.text, cur.text)) pushToken(out, ct.kind, ct.text)
        k++
      } else {
        pushToken(out, cur.kind, cur.text)
      }
    }
  } else {
    if (midA) pushToken(out, 'del', midA)
    if (midB) pushToken(out, 'add', midB)
  }

  if (s > 0) pushToken(out, 'eq', oldText.slice(oldText.length - s))
  return out
}

function pushSpan(out: DiffSpan[], text: string, changed: boolean) {
  if (!text) return
  const prev = out[out.length - 1]
  if (prev && prev.changed === changed) prev.text += text
  else out.push({ text, changed })
}

/**
 * Enriches line-level diff arrays with precise intra-line word/character highlight spans
 * for paired deletion/addition hunks.
 */
export function enrichDiffLines(lines: DiffLine[]): EnrichedDiffLine[] {
  const out: EnrichedDiffLine[] = []
  let i = 0
  while (i < lines.length) {
    if (lines[i].op === ' ') {
      out.push({ op: ' ', text: lines[i].text, spans: [{ text: lines[i].text, changed: false }] })
      i++
      continue
    }
    const dels: DiffLine[] = []
    const adds: DiffLine[] = []
    while (i < lines.length && lines[i].op === '-') dels.push(lines[i++])
    while (i < lines.length && lines[i].op === '+') adds.push(lines[i++])

    const paired = Math.min(dels.length, adds.length)
    const delEnriched: EnrichedDiffLine[] = []
    const addEnriched: EnrichedDiffLine[] = []

    for (let k = 0; k < paired; k++) {
      const tokens = computePreciseInlineDiff(dels[k].text, adds[k].text)
      const dSpans: DiffSpan[] = []
      const aSpans: DiffSpan[] = []
      for (const tok of tokens) {
        if (tok.kind === 'eq') {
          pushSpan(dSpans, tok.text, false)
          pushSpan(aSpans, tok.text, false)
        } else if (tok.kind === 'del') {
          pushSpan(dSpans, tok.text, true)
        } else {
          pushSpan(aSpans, tok.text, true)
        }
      }
      delEnriched.push({ op: '-', text: dels[k].text, spans: dSpans.length ? dSpans : [{ text: dels[k].text, changed: true }] })
      addEnriched.push({ op: '+', text: adds[k].text, spans: aSpans.length ? aSpans : [{ text: adds[k].text, changed: true }] })
    }
    for (let k = paired; k < dels.length; k++) {
      delEnriched.push({ op: '-', text: dels[k].text, spans: [{ text: dels[k].text, changed: true }] })
    }
    for (let k = paired; k < adds.length; k++) {
      addEnriched.push({ op: '+', text: adds[k].text, spans: [{ text: adds[k].text, changed: true }] })
    }
    out.push(...delEnriched, ...addEnriched)
  }
  return out
}

/**
 * Builds a single-flow inline diff stream from DiffLine[] so prose edits read naturally
 * with surgical strikethrough deletions and highlighted insertions.
 */
export function buildInlineDiffStream(lines: DiffLine[]): InlineDiffToken[] {
  const oldLines: string[] = []
  const newLines: string[] = []
  for (const l of lines) {
    if (l.op === ' ') {
      oldLines.push(l.text)
      newLines.push(l.text)
    } else if (l.op === '-') {
      oldLines.push(l.text)
    } else if (l.op === '+') {
      newLines.push(l.text)
    }
  }
  return computePreciseInlineDiff(oldLines.join('\n'), newLines.join('\n'))
}

export function summarizeInlineDiff(tokens: InlineDiffToken[]): DiffSummary {
  let addedChars = 0
  let removedChars = 0
  for (const t of tokens) {
    if (t.kind === 'add') addedChars += t.text.length
    else if (t.kind === 'del') removedChars += t.text.length
  }
  const parts: string[] = []
  if (addedChars > 0) parts.push(`+${addedChars}`)
  if (removedChars > 0) parts.push(`-${removedChars}`)
  const label = parts.length > 0 ? `${parts.join(' / ')} chars` : 'No text change'
  return { addedChars, removedChars, label }
}

export function normalizeRightsOption(rights?: string): 'inference_only' | 'distill_resellable' {
  switch ((rights ?? '').trim().toLowerCase()) {
    case 'distill_resellable':
    case 'commercial':
      return 'distill_resellable'
    default:
      return 'inference_only'
  }
}

export function normalizeFreshnessOption(freshness?: string): 'ephemeral' | 'versioned' | 'evergreen' {
  switch ((freshness ?? '').trim().toLowerCase()) {
    case 'ephemeral':
    case 'live':
    case 'realtime':
      return 'ephemeral'
    case 'evergreen':
    case 'static':
      return 'evergreen'
    default:
      return 'versioned'
  }
}

export function formatRightsLabel(rights?: string): string {
  switch ((rights ?? '').trim().toLowerCase()) {
    case 'distill_resellable':
    case 'commercial':
      return 'Distill & resell'
    case 'inference_only':
    case 'internal':
    case 'citation_only':
    case 'private_use':
    case '':
      return 'Inference only'
    default:
      return rights ? rights.replace(/_/g, ' ') : 'Inference only'
  }
}

export function formatFreshnessLabel(freshness?: string): string {
  switch ((freshness ?? '').trim().toLowerCase()) {
    case 'ephemeral':
    case 'live':
    case 'realtime':
      return 'Ephemeral'
    case 'versioned':
    case 'daily':
    case 'weekly':
    case '':
      return 'Versioned'
    case 'evergreen':
    case 'static':
      return 'Evergreen'
    default:
      return freshness || 'Versioned'
  }
}
