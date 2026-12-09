import { expect, type APIRequestContext, type Page } from '@playwright/test'

export interface PageGuard {
  errors: string[]
  httpFailures: string[]
  allowStatus: (urlSubstring: string, status: number) => void
  assertClean: () => void
}

/**
 * Attaches strict console, pageerror, and HTTP >= 400 guards to a Playwright Page.
 * Any unexpected console error, uncaught exception, or 4xx/5xx API response fails the test.
 */
export function attachPageGuard(page: Page): PageGuard {
  const errors: string[] = []
  const httpFailures: string[] = []
  const allowed: Array<{ match: string; status: number }> = []

  page.on('pageerror', (err) => {
    errors.push(`pageerror: ${err.message}`)
  })
  page.on('console', (msg) => {
    if (msg.type() === 'error') {
      errors.push(`console.error: ${msg.text()}`)
    }
  })
  page.on('response', (res) => {
    const status = res.status()
    if (status >= 400) {
      const url = res.url()
      const ok = allowed.some((a) => url.includes(a.match) && a.status === status)
      if (!ok) {
        httpFailures.push(`${res.request().method()} ${url} -> ${status}`)
      }
    }
  })

  return {
    errors,
    httpFailures,
    allowStatus(urlSubstring: string, status: number) {
      allowed.push({ match: urlSubstring, status })
    },
    assertClean() {
      expect(errors, `Unexpected browser errors:\n${errors.join('\n')}`).toEqual([])
      expect(httpFailures, `Unexpected HTTP >= 400 responses:\n${httpFailures.join('\n')}`).toEqual([])
    }
  }
}

export async function assertNoHorizontalOverflow(page: Page, label: string, maxPx = 2) {
  const metrics = await page.evaluate(() => ({
    scrollWidth: document.documentElement.scrollWidth,
    innerWidth: window.innerWidth,
    overflow: document.documentElement.scrollWidth - window.innerWidth
  }))
  expect(
    metrics.overflow,
    `${label}: horizontal overflow ${metrics.overflow}px (scrollWidth=${metrics.scrollWidth}, innerWidth=${metrics.innerWidth})`
  ).toBeLessThanOrEqual(maxPx)
}

export async function seedMemory(
  request: APIRequestContext,
  opts: { memory: string; text: string; level?: number; supersedes?: number }
): Promise<{ seq: number; shard: string }> {
  const res = await request.post('/v1/remember', {
    headers: { 'Content-Type': 'application/json', 'X-Nektar-CSRF': '1' },
    data: {
      shard: opts.memory,
      text: opts.text,
      ...(typeof opts.level === 'number' ? { level: opts.level } : {}),
      ...(typeof opts.supersedes === 'number' ? { supersedes: opts.supersedes } : {})
    }
  })
  expect(res.ok(), `seedMemory(${opts.memory}) failed: ${res.status()}`).toBeTruthy()
  const body = (await res.json()) as { seq: number; shard?: string }
  return { seq: body.seq, shard: body.shard || opts.memory }
}

export async function seedGroundedReceipt(
  request: APIRequestContext,
  question: string,
  notebook?: string
): Promise<{ receiptToken: string; answer: string }> {
  const res = await request.post('/v1/playground/ask', {
    headers: { 'Content-Type': 'application/json', 'X-Nektar-CSRF': '1' },
    data: {
      question,
      mode: 'local',
      scope: 'all',
      ...(notebook ? { notebook } : {})
    }
  })
  expect(res.ok(), `seedGroundedReceipt failed: ${res.status()}`).toBeTruthy()
  const body = (await res.json()) as { grounded?: boolean; receiptToken?: string; answer?: string }
  expect(body.grounded).toBe(true)
  expect(body.receiptToken).toMatch(/^nektarr1\./)
  return { receiptToken: body.receiptToken!, answer: body.answer || '' }
}

export async function callMcpTool(
  request: APIRequestContext,
  toolName: string,
  args: Record<string, unknown>,
  clientName = 'Cursor'
) {
  const res = await request.post('/mcp', {
    headers: {
      'Content-Type': 'application/json',
      Accept: 'application/json, text/event-stream',
      'X-Nektar-Client': clientName
    },
    data: {
      jsonrpc: '2.0',
      id: `e2e-${Date.now()}-${Math.random().toString(36).slice(2, 6)}`,
      method: 'tools/call',
      params: {
        name: toolName,
        arguments: args
      }
    }
  })
  expect(res.ok(), `MCP ${toolName} failed: ${res.status()}`).toBeTruthy()
  return res
}
