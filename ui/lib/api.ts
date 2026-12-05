type OperatorPrompter = (reason: string) => Promise<string | null>

let prompter: OperatorPrompter | null = null
let csrfInstalled = false

export function installCSRFHeaderInterceptor() {
  if (csrfInstalled || typeof window === 'undefined' || typeof window.fetch !== 'function') return
  csrfInstalled = true
  const origFetch = window.fetch.bind(window)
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

export async function switchNetworkProfile(network: 'main' | 'test', confirm?: string) {
  return operatorJSON<{
    ok: boolean
    network: string
    port: number
    url: string
    daemonLive: boolean
    badgeColor: string
  }>('POST', '/v1/network/switch', { network, ...(confirm ? { confirm } : {}) }, 'Switch active Nektar network profile')
}
