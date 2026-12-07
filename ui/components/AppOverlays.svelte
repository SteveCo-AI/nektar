<script lang="ts">
  import type { DrawerTarget, PulseSignal, Receipt } from '../lib/types'
  import type { AppCommandItem } from '../lib/appActions'
  import InspectorDrawer from './InspectorDrawer.svelte'
  import CommandPalette from './CommandPalette.svelte'
  import OperatorModal from './OperatorModal.svelte'

  interface Props {
    dragDepth: number
    marketEnabled?: boolean
    drawer: DrawerTarget
    fallbackReceipts?: Receipt[]
    pulse?: PulseSignal | null
    canBack: boolean
    backLabel: string
    paletteOpen: boolean
    commands: AppCommandItem[]
    modalMode: 'none' | 'token' | 'confirm'
    modalTitle: string
    modalDetail: string
    toast: { msg: string; isErr: boolean } | null
    onNavigateDrawer: (next: DrawerTarget, pushHistory?: boolean) => void
    onBackDrawer: () => void
    onCloseDrawer: () => void
    onSellRepo: (repo: string) => void
    onForgetMemory: (shard: string, seq: number) => void
    onRefresh: () => Promise<void>
    onClosePalette: () => void
    onResolveToken: (v: string | null) => void
    onResolveConfirm: (ok: boolean) => void
    onToast: (msg: string, isErr?: boolean) => void
  }

  let {
    dragDepth,
    marketEnabled = false,
    drawer,
    fallbackReceipts = [],
    pulse = null,
    canBack,
    backLabel,
    paletteOpen,
    commands,
    modalMode,
    modalTitle,
    modalDetail,
    toast,
    onNavigateDrawer,
    onBackDrawer,
    onCloseDrawer,
    onSellRepo,
    onForgetMemory,
    onRefresh,
    onClosePalette,
    onResolveToken,
    onResolveConfirm,
    onToast
  }: Props = $props()
</script>

{#if dragDepth > 0}
  <div class="drop-overlay" aria-hidden="true">
    <div class="drop-card">
      Drop <code>.receipt.json</code> to verify offline, <code>.nkt</code> Capsule to inspect, or files to import into Memories
    </div>
  </div>
{/if}

<InspectorDrawer
  target={drawer}
  {marketEnabled}
  {fallbackReceipts}
  {pulse}
  {canBack}
  {backLabel}
  onNavigateTarget={onNavigateDrawer}
  onBack={onBackDrawer}
  onSell={onSellRepo}
  onForget={onForgetMemory}
  {onRefresh}
  {onToast}
  onClose={onCloseDrawer}
/>
<CommandPalette open={paletteOpen} {commands} onClose={onClosePalette} />
<OperatorModal
  mode={modalMode}
  title={modalTitle}
  detail={modalDetail}
  {onResolveToken}
  {onResolveConfirm}
/>

{#if toast}
  <div class="toast" class:err={toast.isErr} role="status">{toast.msg}</div>
{/if}

<style>
  .drop-overlay {
    position: fixed;
    inset: 0;
    z-index: 95;
    background: rgb(22 19 18 / 84%);
    backdrop-filter: blur(8px);
    display: grid;
    place-items: center;
    pointer-events: none;
  }
  .drop-card {
    padding: 1.5rem 2.2rem;
    border: 1.5px dashed var(--amber);
    border-radius: var(--radius-lg);
    background: var(--surf);
    color: var(--ink);
    font-size: var(--text-body);
    font-weight: 500;
  }
  .drop-card code {
    color: var(--amber);
    font-family: 'JetBrains Mono', ui-monospace, monospace;
  }
  .toast {
    position: fixed;
    right: 1.25rem;
    bottom: 1.25rem;
    z-index: 120;
    background: var(--ink);
    color: #161312;
    padding: 0.55rem 0.95rem;
    border-radius: 9px;
    font-size: var(--text-sm);
    font-weight: 600;
    box-shadow: 0 12px 32px rgb(0 0 0 / 50%);
  }
  .toast.err {
    background: var(--bad);
    color: #161312;
  }
</style>
