type OperatorPrompter = (reason: string) => Promise<string | null>

let prompter: OperatorPrompter | null = null
let csrfInstalled = false

export function installCSRFHeaderInterceptor() {
  if (csrfInstalled || typeof window === 'undefined' || typeof window.fetch !== 'function') return
  csrfInstalled = true
  const desc = Object.getOwnPropertyDescriptor(window, 'fetch')
  if (desc && !desc.writable && !desc.set) return
  const origFetch = window.fetch.bind(window)
  try {
    window.fetch = (input: RequestInfo | URL, init?: RequestInit) => {
      const method = (init?.method ?? (input instanceof Request ? input.method : 'GET')).toUpperCase()
      if (method !== 'GET' && method !== 'HEAD' && method !== 'OPTIONS') {
        const headers = new Headers(init?.headers ?? (input instanceof Request ? input.headers : undefined))
        if (!headers.has('X-Nektar-CSRF')) {
          headers.set('X-Nektar-CSRF', '1')
        }
        init = { ...init, headers }
      }
      return origFetch(input, init)
    }
  } catch {
    // Host environment exposes a read-only or getter-only window.fetch; explicit X-Nektar-CSRF headers remain active.
  }
}

installCSRFHeaderInterceptor()

export function registerOperatorPrompter(fn: OperatorPrompter) {
  prompter = fn
}

function getStoredOperatorToken(): string | undefined {
  try {
    return sessionStorage.getItem('nektar-operator-token') ?? undefined
  } catch {
    return undefined
  }
}

function setStoredOperatorToken(tok: string) {
  try {
    sessionStorage.setItem('nektar-operator-token', tok)
  } catch {}
}

export interface AuthModeInfo {
  authRequired: boolean
  loopbackBrc100: boolean
  walletMode?: string
  network?: string
  desktopAvailable?: boolean
  desktopEndpoint?: string
  desktopNetwork?: string
}

export async function fetchAuthMode(): Promise<AuthModeInfo | null> {
  try {
    const r = await fetch('/v1/auth/mode')
    if (!r.ok) return null
    return (await r.json()) as AuthModeInfo
  } catch {
    return null
  }
}

export async function unlockLoopbackBrc100(opts?: {
  provider?: string
  endpoint?: string
  auto?: boolean
}): Promise<{ ok: boolean; desktopRequired?: boolean; error?: string }> {
  try {
    const r = await fetch('/v1/auth/brc100', {
      method: 'POST',
      headers: { 'content-type': 'application/json', 'X-Nektar-CSRF': '1' },
      body: JSON.stringify(opts ?? { auto: true })
    })
    const j = (await r.json().catch(() => ({}))) as { ok?: boolean; desktopRequired?: boolean; error?: string }
    return { ok: r.ok && Boolean(j.ok), desktopRequired: j.desktopRequired, error: j.error }
  } catch (e) {
    return { ok: false, error: String(e) }
  }
}

export async function operatorFetch(
  method: string,
  url: string,
  payload?: Record<string, unknown>,
  reason = 'Operator authorization required'
): Promise<Response | null> {
  const exec = (tok?: string) =>
    fetch(url, {
      method,
      headers: {
        'X-Nektar-CSRF': '1',
        ...(payload !== undefined ? { 'content-type': 'application/json' } : {}),
        ...(tok ? { authorization: `Bearer ${tok}` } : {})
      },
      ...(payload !== undefined ? { body: JSON.stringify(payload) } : {})
    })

  let res = await exec(getStoredOperatorToken())
  if (res.status === 401) {
    const unlocked = await unlockLoopbackBrc100({ auto: true })
    if (unlocked.ok) {
      res = await exec(getStoredOperatorToken())
    }
  }
  if (res.status === 401 || res.status === 403) {
    if (!prompter) return res
    const tok = await prompter(reason)
    if (!tok) return null
    setStoredOperatorToken(tok)
    res = await exec(tok)
  }
  return res
}

export async function operatorJSON<T = Record<string, unknown>>(
  method: string,
  url: string,
  payload?: Record<string, unknown>,
  reason = 'Operator authorization required'
): Promise<{ ok: boolean; status: number; data: T & { error?: string } } | null> {
  const res = await operatorFetch(method, url, payload, reason)
  if (!res) return null
  const data = (await res.json().catch(() => ({}))) as T & { error?: string }
  return { ok: res.ok, status: res.status, data }
}

export async function postJSON<T = Record<string, unknown>>(
  url: string,
  payload?: Record<string, unknown>
): Promise<{ ok: boolean; status: number; data: T & { error?: string } }> {
  const res = await fetch(url, {
    method: 'POST',
    headers: { 'content-type': 'application/json', 'X-Nektar-CSRF': '1' },
    body: JSON.stringify(payload ?? {})
  })
  const data = (await res.json().catch(() => ({}))) as T & { error?: string }
  return { ok: res.ok, status: res.status, data }
}

/**
 * Calls Nektar's Streamable HTTP MCP endpoint (`/mcp`), accepting either direct JSON
 * or SSE (`data: {...}`) responses emitted by the official Go MCP SDK.
 */
export async function mcpJsonRpc<T = Record<string, unknown>>(
  method: string,
  params: Record<string, unknown> = {},
  id: string | number = `ui-${Date.now()}`
): Promise<{ ok: boolean; status: number; data: { result?: T; error?: { code?: number; message?: string } } }> {
  const res = await fetch('/mcp', {
    method: 'POST',
    headers: {
      'content-type': 'application/json',
      accept: 'application/json, text/event-stream',
      'X-Nektar-CSRF': '1'
    },
    body: JSON.stringify({ jsonrpc: '2.0', id, method, params })
  })
  const raw = (await res.text().catch(() => '')).trim()
  let jsonText = raw
  if (raw.startsWith('event:') || raw.startsWith('data:') || raw.includes('\ndata:')) {
    for (const line of raw.split('\n')) {
      const trimmed = line.trim()
      if (trimmed.startsWith('data:')) {
        jsonText = trimmed.slice(5).trim()
      }
    }
  }
  let data: { result?: T; error?: { code?: number; message?: string } } = {}
  try {
    if (jsonText) data = JSON.parse(jsonText) as typeof data
  } catch {}
  return { ok: res.ok, status: res.status, data }
}

export async function switchNetworkProfile(network: 'main' | 'test') {
  return operatorJSON<{
    ok: boolean
    network: string
    port: number
    url: string
    daemonLive: boolean
    badgeColor: string
  }>('POST', '/v1/network/switch', { network }, 'Switch active Nektar network profile')
}

export async function proveReceiptBundle(params: {
  token?: string
  memory?: string
  seq?: number
  claim?: number
  query?: string
  allowUnanchored?: boolean
}): Promise<{ ok: boolean; bundle?: Record<string, unknown>; receiptToken?: string; error?: string }> {
  const payload: Record<string, unknown> = { action: 'prove' }
  if (params.token) payload.token = params.token
  if (params.memory) payload.memory = params.memory
  if (params.seq && params.seq > 0) payload.seq = params.seq
  if (typeof params.claim === 'number' && params.claim >= 0) payload.claim = params.claim
  if (params.query) payload.query = params.query
  if (params.allowUnanchored) payload.allowUnanchored = true
  const r = await postJSON<Record<string, unknown>>('/v1/tools/verify', payload)
  if (!r.ok) {
    return { ok: false, error: (r.data.error as string | undefined) ?? `Prove failed (${r.status})` }
  }
  const receiptToken =
    (typeof r.data.receiptToken === 'string' && r.data.receiptToken) ||
    (typeof (r.data.receipt as { token?: string } | undefined)?.token === 'string'
      ? (r.data.receipt as { token?: string }).token
      : undefined)
  return { ok: true, bundle: r.data, receiptToken }
}

export function downloadReceiptBundle(bundle: Record<string, unknown>, baseName: string): string {
  const safe = (baseName || 'nektar').replace(/[^a-zA-Z0-9._-]+/g, '-').replace(/^-+|-+$/g, '') || 'nektar'
  const filename = safe.endsWith('.receipt.json') ? safe : `${safe}.receipt.json`
  const blob = new Blob([JSON.stringify(bundle, null, 2)], { type: 'application/json' })
  const url = URL.createObjectURL(blob)
  const a = document.createElement('a')
  a.href = url
  a.download = filename
  a.click()
  URL.revokeObjectURL(url)
  return filename
}
