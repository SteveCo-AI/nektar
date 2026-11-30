<script lang="ts">
  import type { PulseSignal, State } from '../lib/types'
  import HubsView from './HubsView.svelte'
  import NodeViewPolicyTab from './NodeViewPolicyTab.svelte'
  import NodeViewSystemTab from './NodeViewSystemTab.svelte'

  type Sub = 'hubs' | 'policy' | 'system'

  interface Props {
    s: State
    live: boolean
    pulse?: PulseSignal | null
    sub?: Sub
    onRefresh: () => Promise<void>
    onToast: (msg: string, isErr?: boolean) => void
    onConfirm: (title: string, detail: string) => Promise<boolean>
    onOpenDock: () => void
  }

  let { s, live, pulse = null, sub = $bindable<Sub>('hubs'), onRefresh, onToast, onConfirm, onOpenDock }: Props = $props()
</script>

<div class="view">
  <header class="sticky-head">
    <div class="toprow">
      <h1>Settings</h1>
      <button class="dock-btn" onclick={onOpenDock}>+ Connect AI</button>
    </div>
    <div class="seg">
      <button class="s" class:on={sub === 'hubs'} onclick={() => (sub = 'hubs')}>Hubs</button>
      <button class="s" class:on={sub === 'policy'} onclick={() => (sub = 'policy')}>Policy</button>
      <button class="s" class:on={sub === 'system'} onclick={() => (sub = 'system')}>System</button>
    </div>
  </header>

  {#if sub === 'hubs'}
    <HubsView {s} {pulse} embedded {onRefresh} {onToast} />
  {:else if sub === 'policy'}
    <NodeViewPolicyTab {s} {onRefresh} {onToast} {onConfirm} />
  {:else}
    <NodeViewSystemTab {s} {live} {onRefresh} {onToast} />
  {/if}
</div>

<style>
  .view { display: flex; flex-direction: column; min-height: 100vh; background: #000000; }
  .sticky-head {
    position: sticky; top: 0; z-index: 20;
    background: rgb(0 0 0 / 92%); backdrop-filter: blur(12px);
    border-bottom: 1px solid var(--line);
    padding: 0.85rem 1.25rem 0.72rem; display: grid; gap: 0.72rem;
  }
  .toprow { display: flex; align-items: center; justify-content: space-between; }
  h1 { margin: 0; font-size: 1.08rem; font-weight: 800; letter-spacing: -0.03em; color: #ffffff; }
  .dock-btn {
    background: transparent; border: 1px solid var(--line2); color: #ffffff;
    border-radius: 999px; padding: 0.34rem 0.85rem; font: inherit; font-size: 0.78rem; font-weight: 700; cursor: pointer;
  }
  .dock-btn:hover { border-color: var(--amber); color: var(--amber); }
  .seg {
    display: grid; grid-template-columns: repeat(3, 1fr); gap: 0.22rem;
    background: var(--surf); border: 1px solid var(--line); border-radius: 10px; padding: 0.22rem;
  }
  .s {
    background: none; border: 0; color: var(--mut); font: inherit; font-size: 0.8rem; font-weight: 700;
    padding: 0.42rem 0.25rem; border-radius: 8px; cursor: pointer;
  }
  .s.on { background: #16161a; color: #ffffff; }
</style>
