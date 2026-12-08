<script lang="ts">
  import { unlockLoopbackBrc100, type AuthModeInfo } from '../lib/api'

  interface Props {
    authMode?: AuthModeInfo | null
    initialError?: string
    onUnlocked: () => void
  }
  let { authMode = null, initialError = '', onUnlocked }: Props = $props()

  let token = $state('')
  let provider = $state<'BSV Desktop' | 'Metanet Desktop'>('BSV Desktop')
  let busy = $state(false)
  let err = $state('')

  const effectiveErr = $derived(err || initialError)
  const canUseBrc100 = $derived(Boolean(authMode?.loopbackBrc100))
  const endpoint = $derived((authMode?.desktopEndpoint || 'http://127.0.0.1:3321').replace(/^https?:\/\//, ''))

  async function connectBrc100() {
    if (busy) return
    busy = true
    err = ''
    try {
      const res = await unlockLoopbackBrc100({ provider, auto: false })
      if (!res.ok) {
        err = res.error ?? `Could not connect ${provider}`
        return
      }
      onUnlocked()
    } catch (e2) {
      err = String(e2)
    } finally {
      busy = false
    }
  }

  async function submitToken(e?: Event) {
    e?.preventDefault()
    if (!token.trim()) return
    busy = true
    err = ''
    try {
      const r = await fetch('/v1/auth/session', {
        method: 'POST',
        headers: { 'content-type': 'application/json', 'X-Nektar-CSRF': '1' },
        body: JSON.stringify({ token: token.trim() })
      })
      const j = (await r.json().catch(() => ({}))) as { error?: string }
      if (!r.ok) {
        err = j.error ?? `invalid token (${r.status})`
        return
      }
      token = ''
      onUnlocked()
    } catch (e2) {
      err = String(e2)
    } finally {
      busy = false
    }
  }
</script>

<div class="gate-wrap">
  <div class="gate">
    <div class="gbrand">
      <svg viewBox="0 0 400 400" width="38" height="38" style="border-radius:10px;border:1px solid var(--line)">
        <rect width="400" height="400" fill="#221e1d" rx="84" />
        <path
          fill="#f7991b"
          d="M 195 55 C 178 55 164 63 157 80 C 153 100 149 112 143 124 C 136 139 115 158 93 186 C 80 206 73 226 72 250 C 71 277 79 306 98 329 C 117 352 150 372 190 377 C 232 380 255 356 259 322 C 261 296 274 273 296 251 C 310 234 318 210 318 186 C 318 158 312 137 302 120 C 292 102 276 84 260 74 C 245 64 218 55 195 55 Z"
        />
        <circle cx="307" cy="78" r="38" fill="#f7991b" />
        <ellipse cx="163" cy="190" rx="20" ry="21" fill="#221e1d" />
        <ellipse cx="231" cy="190" rx="20" ry="21" fill="#221e1d" />
        <path d="M 150 265.5 C 161 279 176 287 196 288 C 216 287 230 278 243 265" fill="none" stroke="#221e1d" stroke-width="24" stroke-linecap="round" />
      </svg>
      <div>
        <h1>{canUseBrc100 ? 'Connect BRC-100 Wallet' : 'Unlock nektar'}</h1>
        <p class="gtag">One provable brain for every AI.</p>
        <p class="gmut">
          {#if canUseBrc100}
            Pair with your local BRC-100 wallet on <code>{endpoint}</code> to open Nektar.
          {:else}
            Authenticate with your operator token or BRC-104 wallet identity.
          {/if}
        </p>
      </div>
    </div>

    {#if canUseBrc100}
      <div class="provider-seg" role="group" aria-label="BRC-100 desktop provider">
        <button type="button" class:on={provider === 'BSV Desktop'} onclick={() => (provider = 'BSV Desktop')}>BSV Desktop</button>
        <button type="button" class:on={provider === 'Metanet Desktop'} onclick={() => (provider = 'Metanet Desktop')}>Metanet Desktop</button>
      </div>
      {#if effectiveErr}<p class="gerr">{effectiveErr}</p>{/if}
      <button class="gbtn" type="button" disabled={busy} onclick={() => void connectBrc100()}>
        {busy ? 'Connecting…' : `Connect ${provider}`}
      </button>
      <details class="tok-disclosure">
        <summary>Use operator token instead</summary>
        <form class="tok-form" onsubmit={submitToken}>
          <input
            class="gin"
            type="password"
            bind:value={token}
            placeholder="NEKTAR_HTTP_TOKEN or NEKTAR_OPERATOR_TOKEN"
            autocomplete="current-password"
            disabled={busy}
          />
          <button class="gbtn-sec" type="submit" disabled={busy || !token.trim()}>{busy ? 'Verifying…' : 'Open with token'}</button>
        </form>
      </details>
    {:else}
      <form class="tok-form" onsubmit={submitToken}>
        <input
          class="gin"
          type="password"
          bind:value={token}
          placeholder="NEKTAR_HTTP_TOKEN or NEKTAR_OPERATOR_TOKEN"
          autocomplete="current-password"
          disabled={busy}
        />
        {#if effectiveErr}<p class="gerr">{effectiveErr}</p>{/if}
        <button class="gbtn" type="submit" disabled={busy || !token.trim()}>{busy ? 'Verifying…' : 'Open Nektar'}</button>
      </form>
    {/if}
  </div>
</div>

<style>
  .gate-wrap {
    display: flex;
    min-height: 100vh;
    align-items: center;
    justify-content: center;
    padding: 1.5rem;
  }
  .gate {
    background: var(--surf);
    border: 1px solid var(--line2);
    border-radius: var(--radius-lg);
    padding: 1.75rem;
    max-width: 420px;
    width: 100%;
    box-shadow: var(--shadow-card);
    display: grid;
    gap: 1rem;
  }
  .gbrand {
    display: flex;
    gap: 0.9rem;
    align-items: center;
  }
  h1 {
    margin: 0;
    font-size: 18px;
    color: var(--ink);
  }
  .gtag {
    margin: 0.2rem 0 0;
    font-size: var(--text-sm);
    color: var(--ink2);
    line-height: 1.4;
  }
  .gmut {
    margin: 0.28rem 0 0;
    font-size: 12.5px;
    color: var(--mut);
    line-height: 1.45;
  }
  .provider-seg {
    display: grid;
    grid-template-columns: 1fr 1fr;
    gap: 0.4rem;
    background: var(--bg);
    padding: 0.25rem;
    border-radius: 9px;
    border: 1px solid var(--line);
  }
  .provider-seg button {
    border: 0;
    background: transparent;
    color: var(--mut);
    font: inherit;
    font-size: var(--text-sm);
    font-weight: 500;
    padding: 0.45rem 0.6rem;
    border-radius: 7px;
    cursor: pointer;
  }
  .provider-seg button.on {
    background: var(--surf2);
    color: var(--ink);
    font-weight: 600;
  }
  .tok-disclosure {
    border-top: 1px solid var(--line);
    padding-top: 0.75rem;
  }
  .tok-disclosure summary {
    font-size: 12.5px;
    color: var(--mut);
    cursor: pointer;
    user-select: none;
  }
  .tok-form {
    display: grid;
    gap: 0.75rem;
    margin-top: 0.65rem;
  }
  .gin {
    width: 100%;
    padding: 0.65rem 0.85rem;
    border-radius: 8px;
    border: 1px solid var(--line2);
    background: var(--bg);
    color: var(--ink);
    font-family: 'JetBrains Mono', ui-monospace, monospace;
    font-size: var(--text-sm);
  }
  .gin:focus {
    outline: none;
    border-color: var(--amber);
  }
  .gbtn {
    padding: 0.65rem 1rem;
    border: 0;
    border-radius: 8px;
    background: var(--amber);
    color: var(--on-amber);
    font-weight: 600;
    font-size: var(--text-body);
    cursor: pointer;
  }
  .gbtn:disabled {
    opacity: 0.5;
    cursor: default;
  }
  .gbtn-sec {
    padding: 0.55rem 0.9rem;
    border: 1px solid var(--line2);
    border-radius: 8px;
    background: transparent;
    color: var(--ink2);
    font-weight: 500;
    font-size: var(--text-sm);
    cursor: pointer;
  }
  .gbtn-sec:disabled {
    opacity: 0.45;
    cursor: default;
  }
  .gerr {
    margin: 0;
    color: var(--bad);
    font-size: var(--text-sm);
  }
  code {
    background: var(--bg);
    border: 1px solid var(--line);
    padding: 1px 5px;
    border-radius: 4px;
    font-size: 12px;
    color: var(--amber);
  }
</style>
