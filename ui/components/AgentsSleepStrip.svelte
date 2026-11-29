<script lang="ts">
  import { operatorJSON } from '../lib/api'
  import { agoUnix } from '../lib/format'
  import type { DistillState } from '../lib/types'

  interface Props {
    distill?: DistillState
    totalRecords: number
    onForgetMemory: (shard: string, seq: number) => void
    onInspectRepo: (repo: string) => void
    onRefresh: () => Promise<void>
    onToast: (msg: string, isErr?: boolean) => void
  }

  let { distill, totalRecords, onForgetMemory, onInspectRepo, onRefresh, onToast }: Props = $props()
  let expanded = $state(false)
  let running = $state(false)

  const qList = $derived(distill?.quarantined ?? [])
  const qCount = $derived(Math.max(distill?.quarantinedCount ?? 0, qList.length))
  const dCount = $derived(distill?.distilledCount ?? 0)
  const supCount = $derived(distill?.lastCycle?.totalSuperseded ?? 0)
  const visible = $derived(Boolean(distill) && (totalRecords > 0 || dCount > 0 || qCount > 0))

  async function runSleepCycle() {
    if (running) return
    running = true
    try {
      const res = await operatorJSON<{ totalDistilled?: number; totalQuarantined?: number }>(
        'POST',
        '/v1/distill/run',
        { autoList: false },
        'Run SleepCycle memory distillation & secret scrub'
      )
      if (!res) return
      if (!res.ok) {
        onToast(res.data.error ?? `SleepCycle failed (${res.status})`, true)
        return
      }
      onToast(
        `SleepCycle complete · ${res.data.totalDistilled ?? 0} distilled, ${res.data.totalQuarantined ?? 0} quarantined ✓`
      )
      await onRefresh()
    } catch (e) {
      onToast(String(e), true)
    } finally {
      running = false
    }
  }
</script>

{#if visible}
  <div class="sleep-strip" class:warn={qCount > 0}>
    <div class="ss-main">
      <div class="ss-left">
        <span class="ss-dot" class:amber={qCount > 0}></span>
        <span class="ss-title">SleepCycle</span>
        <span class="ss-stat"><b>{dCount}</b> distilled</span>
        {#if supCount > 0}
          <span class="ss-stat"><b>{supCount}</b> superseded</span>
        {/if}
        {#if qCount > 0}
          <button type="button" class="q-badge" onclick={() => (expanded = !expanded)}>
            🛡 {qCount} secret{qCount === 1 ? '' : 's'} quarantined {expanded ? '▾' : '▸'}
          </button>
        {/if}
      </div>
      <div class="ss-acts">
        <button type="button" class="run-btn" disabled={running} onclick={() => void runSleepCycle()}>
          {running ? 'Distilling…' : '✦ Run SleepCycle'}
        </button>
      </div>
    </div>

    {#if expanded && qList.length > 0}
      <div class="q-drawer">
        {#each qList as q (q.id)}
          <div class="q-row">
            <div class="q-meta">
              <code>#{q.shard}:{q.seq}</code>
              <span class="q-rule">{q.ruleId}</span>
              <span class="q-time">{agoUnix(q.createdAt)}</span>
            </div>
            <div class="q-btns">
              <button type="button" class="q-act" onclick={() => onInspectRepo(q.shard)}>Inspect</button>
              <button type="button" class="q-shred" onclick={() => onForgetMemory(q.shard, q.seq)}>
                Shred Plaintext
              </button>
            </div>
          </div>
        {/each}
      </div>
    {/if}
  </div>
{/if}

<style>
  .sleep-strip {
    border-bottom: 1px solid var(--line);
    background: #0c0b09;
    padding: 0.48rem 1.25rem;
    font-size: 0.74rem;
  }
  .sleep-strip.warn {
    background: linear-gradient(90deg, rgba(247, 153, 27, 0.07), #0c0b09 58%);
  }
  .ss-main {
    display: flex; align-items: center; justify-content: space-between; gap: 0.75rem; flex-wrap: wrap;
  }
  .ss-left, .ss-acts {
    display: flex; align-items: center; gap: 0.55rem; flex-wrap: wrap;
  }
  .ss-dot {
    width: 6.5px; height: 6.5px; border-radius: 50%; background: var(--ok);
  }
  .ss-dot.amber { background: var(--amber); box-shadow: 0 0 8px rgba(247, 153, 27, 0.65); }
  .ss-title {
    font-weight: 800; letter-spacing: 0.06em; text-transform: uppercase;
    font-size: 0.68rem; color: var(--mut2);
  }
  .ss-stat { color: var(--mut); }
  .ss-stat b { color: var(--ink); font-family: ui-monospace, monospace; }
  .q-badge {
    background: rgba(247, 153, 27, 0.14); border: 1px solid rgba(247, 153, 27, 0.36);
    color: var(--amber); border-radius: 999px; padding: 0.1rem 0.55rem;
    font: inherit; font-size: 0.71rem; font-weight: 700; cursor: pointer;
  }
  .run-btn {
    background: none; border: 1px solid var(--line2); color: var(--ink);
    border-radius: 999px; padding: 0.16rem 0.65rem; font: inherit; font-size: 0.71rem;
    font-weight: 700; cursor: pointer;
  }
  .run-btn:hover { border-color: var(--amber); color: var(--amber); }
  .run-btn:disabled { opacity: 0.45; cursor: default; }
  .q-drawer {
    margin-top: 0.5rem; padding-top: 0.45rem; border-top: 1px dashed var(--line);
    display: grid; gap: 0.35rem;
  }
  .q-row {
    display: flex; align-items: center; justify-content: space-between; gap: 0.6rem;
    padding: 0.3rem 0.5rem; background: #13100d; border: 1px solid var(--line); border-radius: 7px;
  }
  .q-meta { display: flex; align-items: center; gap: 0.5rem; flex-wrap: wrap; }
  .q-meta code { color: var(--amber); font-family: ui-monospace, monospace; font-weight: 700; }
  .q-rule {
    background: rgba(229, 83, 75, 0.14); color: #ff9b94; border: 1px solid rgba(229, 83, 75, 0.32);
    border-radius: 4px; padding: 0.04rem 0.38rem; font-family: ui-monospace, monospace; font-size: 0.68rem;
  }
  .q-time { color: var(--mut2); font-size: 0.69rem; }
  .q-btns { display: flex; gap: 0.35rem; }
  .q-act {
    background: none; border: 1px solid var(--line2); color: var(--ink);
    border-radius: 5px; padding: 0.14rem 0.46rem; font: inherit; font-size: 0.69rem; cursor: pointer;
  }
  .q-shred {
    background: rgba(229, 83, 75, 0.14); border: 1px solid rgba(229, 83, 75, 0.35); color: #ffb3ad;
    border-radius: 5px; padding: 0.14rem 0.48rem; font: inherit; font-size: 0.69rem; font-weight: 700; cursor: pointer;
  }
</style>
