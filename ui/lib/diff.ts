import type { DiffLine } from './types'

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

export function formatRightsLabel(rights?: string): string {
  switch (rights) {
    case 'commercial':
      return 'Commercial'
    case 'internal':
      return 'Internal'
    case 'citation_only':
      return 'Citation only'
    case 'private_use':
      return 'Private use'
    default:
      return rights ? rights.replace(/_/g, ' ') : 'Commercial'
  }
}

export function formatFreshnessLabel(freshness?: string): string {
  switch (freshness) {
    case 'live':
      return 'Live'
    case 'daily':
      return 'Daily'
    case 'weekly':
      return 'Weekly'
    case 'static':
      return 'Static'
    default:
      return freshness || 'Daily'
  }
}
