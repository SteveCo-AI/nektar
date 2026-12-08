<script lang="ts">
  interface Props {
    mode: 'none' | 'token' | 'confirm'
    title: string
    detail: string
    onResolveToken: (tok: string | null) => void
    onResolveConfirm: (ok: boolean) => void
  }

  let { mode, title, detail, onResolveToken, onResolveConfirm }: Props = $props()
  let tok = $state('')
  let inputEl = $state<HTMLInputElement | null>(null)

  $effect(() => {
    if (mode === 'token') {
      tok = ''
      queueMicrotask(() => inputEl?.focus())
    }
  })

  function onKey(e: KeyboardEvent) {
    if (e.key === 'Escape' && mode !== 'none') {
      if (mode === 'token') onResolveToken(null)
      else onResolveConfirm(false)
    }
  }

  function submitTok(e?: Event) {
    e?.preventDefault()
    if (!tok.trim()) return
    const v = tok.trim()
    tok = ''
    onResolveToken(v)
  }
</script>

<svelte:window onkeydown={onKey} />

{#if mode !== 'none'}
  <!-- svelte-ignore a11y_click_events_have_key_events -->
  <!-- svelte-ignore a11y_no_static_element_interactions -->
  <div class="overlay" onclick={() => (mode === 'token' ? onResolveToken(null) : onResolveConfirm(false))}>
    <div class="modal" onclick={(e) => e.stopPropagation()}>
      <h3>{title}</h3>
      <p class="mut">{detail}</p>
      {#if mode === 'token'}
        <form onsubmit={submitTok} class="form">
          <input bind:this={inputEl} class="in" type="password" bind:value={tok} placeholder="NEKTAR_OPERATOR_TOKEN" autocomplete="current-password" />
          <div class="acts">
            <button type="button" class="ghost" onclick={() => onResolveToken(null)}>Cancel</button>
            <button type="submit" class="pri" disabled={!tok.trim()}>Authorize</button>
          </div>
        </form>
      {:else}
        <div class="acts">
          <button class="ghost" onclick={() => onResolveConfirm(false)}>Cancel</button>
          <button class="pri" onclick={() => onResolveConfirm(true)}>Confirm</button>
        </div>
      {/if}
    </div>
  </div>
{/if}

<style>
  .overlay {
    position: fixed; inset: 0; z-index: 90;
    background: var(--backdrop-strong); backdrop-filter: blur(4px);
    display: grid; place-items: center; padding: 1rem;
  }
  .modal {
    width: min(420px, 100%); background: var(--surf); border: 1px solid var(--line2);
    border-radius: var(--radius-lg); padding: 1.3rem; display: grid; gap: 0.85rem;
    box-shadow: var(--shadow-card);
  }
  h3 { margin: 0; font-size: 16px; }
  .mut { margin: 0; color: var(--mut); font-size: var(--text-sm); line-height: 1.45; }
  .form { display: grid; gap: 0.85rem; }
  .in {
    width: 100%; background: var(--bg); border: 1px solid var(--line2); border-radius: 8px;
    color: var(--ink); padding: 0.58rem 0.78rem; font-family: 'JetBrains Mono', ui-monospace, monospace; font-size: var(--text-sm); outline: none;
  }
  .in:focus { border-color: var(--amber); }
  .acts { display: flex; justify-content: flex-end; gap: 0.5rem; }
  .ghost {
    background: transparent; border: 1px solid var(--line2); color: var(--mut);
    border-radius: 8px; padding: 0.44rem 0.9rem; font: inherit; font-size: var(--text-sm); font-weight: 500; cursor: pointer;
  }
  .pri {
    background: var(--amber); color: var(--on-amber); border: 0; border-radius: 8px;
    padding: 0.44rem 1rem; font: inherit; font-size: var(--text-sm); font-weight: 600; cursor: pointer;
  }
  .pri:disabled { opacity: 0.45; }
</style>
