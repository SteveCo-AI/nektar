<script lang="ts">
  import type { DrawerTarget, PulseSignal, RepoSummary, WatchedRepoInfo } from '../lib/types'
  import type { AppCommandItem } from '../lib/appActions'
  import DetailDrawer from './DetailDrawer.svelte'
  import CommandPalette from './CommandPalette.svelte'
  import CapsuleModal from './CapsuleModal.svelte'
  import IngestModal from './IngestModal.svelte'
  import DockModal from './DockModal.svelte'
  import OperatorModal from './OperatorModal.svelte'

  interface Props {
    dragDepth: number
    drawer: DrawerTarget
    pulse?: PulseSignal | null
    paletteOpen: boolean
    initialPaletteMode?: 'cmd' | 'ask'
    commands: AppCommandItem[]
    repos?: RepoSummary[]
    watchedRepos?: WatchedRepoInfo[]
    treasuryFunded?: boolean
    capsuleFile: File | null
    ingestOpen: boolean
    ingestFiles: File[]
    dockOpen: boolean
    modalMode: 'none' | 'token' | 'confirm'
    modalTitle: string
    modalDetail: string
    toast: { msg: string; isErr: boolean } | null
    onPickCapsuleFile: (f: File) => void
    onCloseDrawer: () => void
    onClosePalette: () => void
    onCloseCapsule: () => void
    onCloseIngest: () => void
    onCloseDock: () => void
    onResolveToken: (v: string | null) => void
    onResolveConfirm: (ok: boolean) => void
    onToast: (msg: string, isErr?: boolean) => void
    onRefresh: () => Promise<void>
    onImportedRepo: (repo: string) => void
  }

  let {
    dragDepth,
    drawer,
    pulse = null,
    paletteOpen,
    initialPaletteMode = 'cmd',
    commands,
    repos = [],
    watchedRepos = [],
    treasuryFunded = false,
    capsuleFile,
    ingestOpen,
    ingestFiles,
    dockOpen,
    modalMode,
    modalTitle,
    modalDetail,
    toast,
    onPickCapsuleFile,
    onCloseDrawer,
    onClosePalette,
    onCloseCapsule,
    onCloseIngest,
    onCloseDock,
    onResolveToken,
    onResolveConfirm,
    onToast,
    onRefresh,
    onImportedRepo
  }: Props = $props()

  let capsulePickerEl = $state<HTMLInputElement | null>(null)

  export function openCapsulePicker() {
    capsulePickerEl?.click()
  }
</script>

<input
  bind:this={capsulePickerEl}
  type="file"
  accept=".nkt,application/octet-stream"
  class="hidden-file"
  onchange={(e) => {
    const inp = e.currentTarget as HTMLInputElement
    const f = inp.files?.[0] ?? null
    inp.value = ''
    if (f) onPickCapsuleFile(f)
  }}
/>

{#if dragDepth > 0}
  <div class="drop-overlay" aria-hidden="true">
    <div class="drop-card">
      Drop <code>.nkt</code> Capsule to verify offline, or files to import into a Memory
    </div>
  </div>
{/if}

<DetailDrawer target={drawer} {pulse} {onToast} onClose={onCloseDrawer} />
<CommandPalette open={paletteOpen} initialMode={initialPaletteMode} {commands} {repos} onClose={onClosePalette} onOpenRepo={onImportedRepo} {onToast} />
<CapsuleModal file={capsuleFile} onClose={onCloseCapsule} {onToast} {onRefresh} onImported={onImportedRepo} />
<IngestModal
  open={ingestOpen}
  initialFiles={ingestFiles}
  {watchedRepos}
  {treasuryFunded}
  onClose={onCloseIngest}
  {onToast}
  {onRefresh}
  onOpenRepo={onImportedRepo}
/>
<DockModal open={dockOpen} onClose={onCloseDock} />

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
  .hidden-file {
    position: fixed;
    width: 1px;
    height: 1px;
    opacity: 0;
    pointer-events: none;
  }
  .drop-overlay {
    position: fixed;
    inset: 0;
    z-index: 95;
    background: rgb(9 9 11 / 82%);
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
    color: #09090b;
    padding: 0.55rem 0.95rem;
    border-radius: 9px;
    font-size: var(--text-sm);
    font-weight: 600;
    box-shadow: 0 12px 32px rgb(0 0 0 / 50%);
  }
  .toast.err {
    background: var(--bad);
    color: #09090b;
  }
</style>
