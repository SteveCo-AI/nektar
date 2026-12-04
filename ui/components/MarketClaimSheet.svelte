<script lang="ts">
  import { operatorJSON } from '../lib/api'
  import { fmtSats, prettyMemoryName } from '../lib/format'
  import type { ClaimableMatch, MarketTapeEvent } from '../lib/types'

  interface ScrubResp {
    verdict: 'clean' | 'redacted' | 'blocked' | string
    sanitizedText: string
    redactions: number
    blockedRule?: string
  }

  interface Props {
    match: ClaimableMatch | null
    onClose: () => void
    onRefresh: () => Promise<void>
    onToast: (msg: string, isErr?: boolean) => void
    onLocalPulse?: (event: string, tape?: MarketTapeEvent) => void
  }

  let { match, onClose, onRefresh, onToast, onLocalPulse }: Props = $props()

  let draftText = $state('')
  let verdict = $state('clean')
  let redactions = $state(0)
  let blockedRule = $state('')
  let checking = $state(false)
  let selling = $state(false)

  $effect(() => {
    if (match) {
      draftText = match.scrubbedPreview || match.rawPreview
      verdict = match.verdict
      redactions = match.redactions
      blockedRule = ''
    }
  })

  async function recheckScrub(txt: string) {
    if (!txt.trim()) return
    checking = true
    try {
      const r = await operatorJSON<ScrubResp>(
        'POST',
        '/v1/market/claim-preview',
        { text: txt },
        'Preview PII & secret scrub'
      )
      if (r && r.ok) {
        verdict = r.data.verdict
        redactions = r.data.redactions ?? 0
        blockedRule = r.data.blockedRule ?? ''
        if (r.data.verdict !== 'blocked' && r.data.sanitizedText) {
          draftText = r.data.sanitizedText
        }
      }
    } finally {
      checking = false
    }
  }

  async function claimAndSell() {
    if (!match || selling || verdict === 'blocked' || !draftText.trim()) return
    selling = true
    try {
      const price = Math.max(1, Math.floor(match.rewardSats || 50))
      const dom = match.domain || match.matchShard || 'general'
      const res = await operatorJSON<{ shard?: string; bountySubmitted?: boolean }>(
        'POST',
        '/v1/tools/sellCapsule',
        {
          text: draftText.trim(),
          domains: [dom],
          priceSats: price,
          description: match.question.slice(0, 140),
          bountyId: match.bountyId || undefined
        },
        `Scrub & sell capsule for +${fmtSats(price)} sats`
      )
      if (!res) return
      if (!res.ok) {
        onToast(res.data.error ?? `Claim failed (${res.status})`, true)
        return
      }
      onLocalPulse?.('tool:sell', {
        id: `claim-${Date.now()}`,
        kind: 'offer',
        side: 'sell',
        domains: [dom],
        summary: draftText.slice(0, 120),
        sats: price,
        shard: res.data.shard ?? dom,
        status: 'listed',
        isSelf: true,
        at: Date.now()
      })
      onToast(`Scrubbed & listed capsule for +${fmtSats(price)} sats ✓`)
      await onRefresh()
      onClose()
    } catch (e) {
      onToast(String(e), true)
    } finally {
      selling = false
    }
  }
</script>

{#if match}
  <!-- svelte-ignore a11y_click_events_have_key_events -->
  <!-- svelte-ignore a11y_no_static_element_interactions -->
  <div class="overlay" onclick={onClose}>
    <div class="sheet" onclick={(e) => e.stopPropagation()}>
      <div class="shead">
        <h3>Fulfill buyer request · +{fmtSats(match.rewardSats || 50)} sats</h3>
        <button class="x" onclick={onClose} aria-label="Close">×</button>
      </div>

      <div class="sbody">
        <div class="qbox">
          <span class="qdom">#{match.domain || 'general'}</span>
          <p>{match.question}</p>
        </div>

        <div class="diff-grid">
          <div class="dcol">
            <div class="dhd">
              <span>Memory: {prettyMemoryName(match.matchShard)}</span>
              <small>Never leaves un-scrubbed</small>
            </div>
            <pre class="raw-pre">{match.rawPreview}</pre>
          </div>

          <div class="dcol">
            <div class="dhd">
              <span>Scrubbed Capsule</span>
              {#if verdict === 'blocked'}
                <span class="vpill bad">Blocked: {blockedRule}</span>
              {:else if redactions > 0}
                <span class="vpill warn">{redactions} redacted</span>
              {:else}
                <span class="vpill ok">Clean ✓</span>
              {/if}
            </div>
            <textarea
              bind:value={draftText}
              rows="5"
              onblur={() => void recheckScrub(draftText)}
            ></textarea>
          </div>
        </div>
      </div>

      <div class="sfoot">
        <button type="button" class="sec-btn" disabled={checking} onclick={() => void recheckScrub(draftText)}>
          {checking ? 'Checking…' : 'Re-check privacy'}
        </button>
        <button
          type="button"
          class="pri-btn"
          disabled={selling || verdict === 'blocked' || !draftText.trim()}
          onclick={() => void claimAndSell()}
        >
          {selling ? 'Listing…' : `Scrub & sell +${fmtSats(match.rewardSats || 50)} sats`}
        </button>
      </div>
    </div>
  </div>
{/if}

<style>
  .overlay {
    position: fixed; inset: 0; z-index: 85;
    background: rgb(0 0 0 / 68%); backdrop-filter: blur(5px);
    display: grid; place-items: center; padding: 1rem;
  }
  .sheet {
    width: min(640px, 100%); background: var(--surf); border: 1px solid var(--line2);
    border-radius: var(--radius-lg); box-shadow: 0 24px 64px rgb(0 0 0 / 75%); overflow: hidden;
  }
  .shead {
    display: flex; justify-content: space-between; align-items: center; gap: 1rem;
    padding: 0.95rem 1.15rem; border-bottom: 1px solid var(--line);
  }
  .shead h3 { margin: 0; font-size: 15px; color: var(--ink); }
  .x { background: none; border: 0; color: var(--mut); font-size: 1.25rem; cursor: pointer; }
  .sbody { padding: 1rem 1.15rem; display: grid; gap: 0.85rem; }
  .qbox {
    display: flex; align-items: baseline; gap: 0.55rem;
    padding: 0.65rem 0.8rem; background: var(--bg); border: 1px solid var(--line); border-radius: 9px;
  }
  .qdom {
    font-family: 'JetBrains Mono', ui-monospace, monospace; font-size: 12px; font-weight: 600; color: var(--amber);
  }
  .qbox p { margin: 0; font-size: var(--text-sm); color: var(--ink); }
  .diff-grid { display: grid; grid-template-columns: 1fr 1fr; gap: 0.75rem; }
  @media (max-width: 640px) { .diff-grid { grid-template-columns: 1fr; } }
  .dcol { display: grid; gap: 0.38rem; align-content: start; }
  .dhd { display: flex; justify-content: space-between; align-items: center; gap: 0.4rem; font-size: 12px; color: var(--mut); }
  .raw-pre, textarea {
    margin: 0; background: var(--bg); border: 1px solid var(--line2); border-radius: 8px;
    padding: 0.6rem 0.7rem; color: var(--ink); font: 400 12.5px/1.45 'JetBrains Mono', ui-monospace, monospace;
    white-space: pre-wrap; word-break: break-word; min-height: 112px; box-sizing: border-box;
  }
  .raw-pre { color: var(--mut); }
  textarea { width: 100%; resize: vertical; outline: none; border-color: var(--ok-line); }
  .vpill {
    font-size: 11.5px; font-weight: 600; padding: 1px 7px; border-radius: 999px;
  }
  .vpill.ok { background: var(--ok-soft); color: var(--ok); }
  .vpill.warn { background: var(--amber-soft); color: var(--amber); }
  .vpill.bad { background: var(--bad-soft); color: var(--bad); }
  .sfoot {
    display: flex; justify-content: flex-end; gap: 0.55rem;
    padding: 0.75rem 1.15rem; border-top: 1px solid var(--line); background: var(--bg);
  }
  .sec-btn {
    background: transparent; border: 1px solid var(--line2); color: var(--ink2);
    border-radius: 8px; padding: 0.42rem 0.8rem; font: inherit; font-size: var(--text-sm); font-weight: 500; cursor: pointer;
  }
  .pri-btn {
    background: var(--amber); border: 0; color: #09090b;
    border-radius: 8px; padding: 0.42rem 0.95rem; font: inherit; font-size: var(--text-sm); font-weight: 600; cursor: pointer;
  }
  .pri-btn:disabled, .sec-btn:disabled { opacity: 0.45; cursor: default; }
</style>
