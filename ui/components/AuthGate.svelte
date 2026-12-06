<script lang="ts">
  interface Props {
    onUnlocked: () => void
  }
  let { onUnlocked }: Props = $props()

  let token = $state('')
  let busy = $state(false)
  let err = $state('')

  async function submit(e?: Event) {
    e?.preventDefault()
    if (!token.trim()) return
    busy = true
    err = ''
    try {
      const r = await fetch('/v1/auth/session', {
        method: 'POST',
        headers: { 'content-type': 'application/json' },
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
  <form class="gate" onsubmit={submit}>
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
        <h1>Unlock nektar</h1>
        <p class="gtag">One provable brain for every AI.</p>
        <p class="gmut">Enter your token or run <code>nektar up --open</code> for one-click pairing.</p>
      </div>
    </div>
    <input
      class="gin"
      type="password"
      bind:value={token}
      placeholder="NEKTAR_HTTP_TOKEN or NEKTAR_OPERATOR_TOKEN"
      autocomplete="current-password"
      disabled={busy}
    />
    {#if err}<p class="gerr">{err}</p>{/if}
    <button class="gbtn" type="submit" disabled={busy || !token.trim()}>{busy ? 'Verifying…' : 'Open Nektar'}</button>
    <p class="ghint">Tip: run <code>nektar up --open</code> for one-click pairing or <code>nektar status</code> for local info.</p>
  </form>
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
    box-shadow: 0 24px 60px rgb(0 0 0 / 65%);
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
  .gmut,
  .ghint {
    margin: 0.28rem 0 0;
    font-size: 12.5px;
    color: var(--mut);
    line-height: 1.45;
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
    color: #161312;
    font-weight: 600;
    font-size: var(--text-body);
    cursor: pointer;
  }
  .gbtn:disabled {
    opacity: 0.5;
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
