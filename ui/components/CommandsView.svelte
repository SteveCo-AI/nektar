<script lang="ts">
  import type { RoleMode, State } from '../lib/types'

  interface Props {
    s: State
    roleMode: RoleMode
    onToast: (msg: string, isErr?: boolean) => void
  }

  let { s, roleMode, onToast }: Props = $props()

  type RoleTag = 'ai' | 'operator' | 'infra'
  type CmdEntry = {
    name: string
    group: string
    roles: RoleTag[]
    roleLabel: string
    desc: string
    cmd: string
  }

  let search = $state('')
  let filterRole = $state<'all' | RoleTag>('all')
  let copiedName = $state('')

  const isMain = $derived(s.network === 'main')
  const netFlags = $derived(isMain ? ' --mainnet --confirm I_UNDERSTAND' : '')
  const sampleRepo = $derived(s.repos?.[0]?.repo || 'ops')

  const entries = $derived<CmdEntry[]>([
    // Start & AI Docking
    {
      name: 'nektar up',
      group: 'Start & AI Docking',
      roles: ['ai', 'operator'],
      roleLabel: 'AI user · Operator',
      desc: 'Start background daemon, auto-dock installed AI apps, and verify a live Receipt.',
      cmd: `nektar up${netFlags}`
    },
    {
      name: 'nektar dock',
      group: 'Start & AI Docking',
      roles: ['ai'],
      roleLabel: 'AI user',
      desc: 'Wire Claude Code, Cursor, Codex, Hermes, VS Code, or OpenAI proxy without clobbering config.',
      cmd: 'nektar dock --client auto'
    },
    {
      name: 'nektar open',
      group: 'Start & AI Docking',
      roles: ['ai', 'operator'],
      roleLabel: 'AI user · Operator',
      desc: 'Open this local Live Nektar Core cockpit in your browser.',
      cmd: 'nektar open --start'
    },
    {
      name: 'nektar status / doctor',
      group: 'Start & AI Docking',
      roles: ['ai', 'operator'],
      roleLabel: 'AI user · Operator',
      desc: 'Inspect node identity, balance, policy hash, and run full health diagnostics.',
      cmd: 'nektar doctor'
    },
    {
      name: 'nektar mcp',
      group: 'Start & AI Docking',
      roles: ['ai'],
      roleLabel: 'AI user',
      desc: 'Run stdio MCP bridge (auto-connects to the shared local daemon).',
      cmd: `nektar mcp --network ${s.network || 'testnet'}`
    },

    // Memories & Git History
    {
      name: 'nektar memories',
      group: 'Memories & Git History',
      roles: ['ai', 'operator'],
      roleLabel: 'AI user · Operator',
      desc: 'List all local Memories with branches, commit counts, and anchor/<N> tags.',
      cmd: 'nektar memories'
    },
    {
      name: 'nektar commit',
      group: 'Memories & Git History',
      roles: ['ai', 'operator'],
      roleLabel: 'AI user · Operator',
      desc: 'Commit a signed fact or file to a Memory and anchor its Merkle root on BSV.',
      cmd: `nektar commit -memory ${sampleRepo} -m "Note" -text "Verified fact here" -anchor`
    },
    {
      name: 'nektar recall',
      group: 'Memories & Git History',
      roles: ['ai', 'operator'],
      roleLabel: 'AI user · Operator',
      desc: 'Recall authorized facts with offline SPV checks and optional time-travel (-at anchor/0).',
      cmd: `nektar recall -memory ${sampleRepo} -query "your query" -spv`
    },
    {
      name: 'nektar log / diff / blame',
      group: 'Memories & Git History',
      roles: ['ai', 'operator'],
      roleLabel: 'AI user · Operator',
      desc: 'Inspect signed commit history, diffs between anchors, and line-by-line provenance blame.',
      cmd: `nektar log ${sampleRepo} -n 15`
    },
    {
      name: 'nektar ingest',
      group: 'Memories & Git History',
      roles: ['ai', 'operator'],
      roleLabel: 'AI user · Operator',
      desc: 'Structurally chunk and import folders, notes, or HTTPS docs with dry-run secret scrubbing.',
      cmd: `nektar ingest ./docs -memory ${sampleRepo} --dry-run`
    },
    {
      name: 'nektar watch',
      group: 'Memories & Git History',
      roles: ['ai'],
      roleLabel: 'AI user',
      desc: 'Index and watch a local Git repository with Tree-sitter into a private code-* Memory.',
      cmd: 'nektar watch .'
    },
    {
      name: 'nektar verify',
      group: 'Memories & Git History',
      roles: ['ai', 'operator'],
      roleLabel: 'AI user · Operator',
      desc: 'Verify a nektarr1.* Memory Receipt, nektarx1.* Box Receipt, or .nkt Capsule offline.',
      cmd: 'nektar verify -token "nektarr1.<token>"'
    },
    {
      name: 'nektar forget',
      group: 'Memories & Git History',
      roles: ['ai', 'operator'],
      roleLabel: 'AI user · Operator',
      desc: 'Crypto-shred a fragment’s historical decryption keys while preserving its Merkle commitment.',
      cmd: `nektar forget ${sampleRepo} -seq 1`
    },

    // Capsules & WASM Boxes
    {
      name: 'nektar export / import',
      group: 'Capsules & WASM Boxes',
      roles: ['ai', 'operator'],
      roleLabel: 'AI user · Operator',
      desc: 'Export a self-verifying .nkt Capsule or verify and 3-way merge a shared .nkt file.',
      cmd: `nektar export -memory ${sampleRepo} -out ./${sampleRepo}.nkt`
    },
    {
      name: 'nektar sell',
      group: 'Capsules & WASM Boxes',
      roles: ['operator'],
      roleLabel: 'Operator',
      desc: 'Run fail-closed secret/PII scrubbing, anchor, and list a Capsule across connected Hubs.',
      cmd: `nektar sell -memory ${sampleRepo} -domains ${sampleRepo} -price 50 -text "Verified operational checklist"`
    },
    {
      name: 'nektar buy',
      group: 'Capsules & WASM Boxes',
      roles: ['ai', 'operator'],
      roleLabel: 'AI user · Operator',
      desc: 'Buy a verified Capsule atomically over Hubs (auto-posts a 0%-CPU bounty if 0 offers match).',
      cmd: `nektar buy -domains ${sampleRepo} -question "Verified guide" -max 100`
    },
    {
      name: 'nektar box publish',
      group: 'Capsules & WASM Boxes',
      roles: ['operator'],
      roleLabel: 'Operator',
      desc: 'Publish a deterministic pay-per-call WASM Box with pre-pay JSON Schema validation.',
      cmd: 'nektar box publish --demo --name my-box --price 25'
    },
    {
      name: 'nektar box call',
      group: 'Capsules & WASM Boxes',
      roles: ['ai', 'operator'],
      roleLabel: 'AI user · Operator',
      desc: 'Invoke a WASM Box (bad inputs reject at 0 sats; valid calls return a signed nektarx1.* Receipt).',
      cmd: `nektar box call my-box --url ${typeof window !== 'undefined' ? window.location.origin : 'http://127.0.0.1:18420'} --input '{"age":42}'`
    },

    // Wallet & Safety
    {
      name: 'nektar wallet',
      group: 'Wallet & Security',
      roles: ['operator'],
      roleLabel: 'Operator',
      desc: 'Inspect wallet status, deposit QR address, UTXOs, BSV Desktop funding, sends, or sweeps.',
      cmd: 'nektar wallet address --qr'
    },
    {
      name: 'nektar policy',
      group: 'Wallet & Security',
      roles: ['operator'],
      roleLabel: 'Operator',
      desc: 'Approve, inspect, or revoke autonomous buyer/seller spending guardrails.',
      cmd: `nektar policy approve --preset both --domains ${sampleRepo}${isMain ? ' --confirm I_UNDERSTAND' : ''}`
    },
    {
      name: 'nektar backup',
      group: 'Wallet & Security',
      roles: ['operator'],
      roleLabel: 'Operator',
      desc: 'Create, verify, or restore WAL-safe AES-256-GCM + BRC-42 encrypted backups.',
      cmd: 'nektar backup now --out ./backups --keep 14'
    },
    {
      name: 'nektar check-mainnet',
      group: 'Wallet & Security',
      roles: ['operator'],
      roleLabel: 'Operator',
      desc: 'Verify live Mainnet dual-witness PoW headers, settlement broadcaster, and SpendGuard readiness.',
      cmd: 'nektar check-mainnet -live'
    },

    // Hubs & Infrastructure (Optional)
    {
      name: 'nektar hub list / join',
      group: 'Hubs & Infrastructure (Optional)',
      roles: ['infra', 'operator'],
      roleLabel: 'Optional · Infra',
      desc: 'Browse or join public discovery Hubs (not required to host one yourself).',
      cmd: 'nektar hub join https://overlay.nektar.run'
    },
    {
      name: 'nektar hub up',
      group: 'Hubs & Infrastructure (Optional)',
      roles: ['infra'],
      roleLabel: 'Optional · Infra',
      desc: 'Deploy a native, zero-Docker bare-origin LightBSV Overlay Hub with automatic TLS.',
      cmd: `nektar hub up --domain overlay.example.com${netFlags}`
    },
    {
      name: 'nektar bstore-provider',
      group: 'Hubs & Infrastructure (Optional)',
      roles: ['infra'],
      roleLabel: 'Optional · Infra',
      desc: 'Initialize and operate a LightBSV BRC-178 content-addressed storage provider.',
      cmd: 'nektar bstore-provider init -data ./bstore-data'
    },
    {
      name: 'nektar publish',
      group: 'Hubs & Infrastructure (Optional)',
      roles: ['infra', 'operator'],
      roleLabel: 'Optional · Infra',
      desc: 'Publish a Memory tree or directory onto a verifiable LightBSV bweb site.',
      cmd: `nektar publish -memory ${sampleRepo} -host docs.example.com --no-wait`
    }
  ])

  const filtered = $derived.by(() => {
    const q = search.trim().toLowerCase()
    return entries.filter((e) => {
      const roleMatch = filterRole === 'all' ? (roleMode === 'ai' ? !e.roles.every((r) => r === 'infra') : true) : e.roles.includes(filterRole)
      const qMatch = !q || `${e.name} ${e.group} ${e.desc} ${e.cmd}`.toLowerCase().includes(q)
      return roleMatch && qMatch
    })
  })

  const grouped = $derived.by(() => {
    const map = new Map<string, CmdEntry[]>()
    for (const item of filtered) {
      const list = map.get(item.group) ?? []
      list.push(item)
      map.set(item.group, list)
    }
    return Array.from(map.entries())
  })

  async function copyCmd(name: string, cmd: string) {
    await navigator.clipboard.writeText(cmd).catch(() => {})
    copiedName = name
    onToast('Command copied')
    setTimeout(() => {
      if (copiedName === name) copiedName = ''
    }, 1400)
  }
</script>

<div class="page">
  <header class="head">
    <div>
      <h1>CLI Commands</h1>
      <p class="sub">
        Context-aware commands tailored to your active <strong>{isMain ? 'Mainnet' : s.network}</strong> node and <code>{sampleRepo}</code> Memory.
      </p>
    </div>
    <a class="docs-link" href="https://nektar.run/docs/" target="_blank" rel="noreferrer">
      Full 50+ command handbook ↗
    </a>
  </header>

  <div class="bar">
    <input type="search" class="search-in" bind:value={search} placeholder="Filter commands, flags, or topics…" />
    <div class="seg" role="tablist" aria-label="Filter by role">
      <button type="button" class:on={filterRole === 'all'} onclick={() => (filterRole = 'all')}>All</button>
      <button type="button" class:on={filterRole === 'ai'} onclick={() => (filterRole = 'ai')}>AI user</button>
      <button type="button" class:on={filterRole === 'operator'} onclick={() => (filterRole = 'operator')}>Operator</button>
      <button type="button" class:on={filterRole === 'infra'} onclick={() => (filterRole = 'infra')}>Infra (optional)</button>
    </div>
  </div>

  {#if grouped.length === 0}
    <div class="empty">No matching CLI commands. Clear your filter or switch to All.</div>
  {:else}
    {#each grouped as [groupName, items] (groupName)}
      <section class="group">
        <h2>{groupName}</h2>
        <div class="cards">
          {#each items as item (item.name)}
            <article class="cmd-card">
              <div class="ctop">
                <strong class="mono">{item.name}</strong>
                <span class="mut sm-txt">{item.roleLabel}</span>
              </div>
              <p class="cdesc">{item.desc}</p>
              <div class="cex">
                <code class="mono">{item.cmd}</code>
                <button type="button" class="copy-btn" onclick={() => void copyCmd(item.name, item.cmd)}>
                  {copiedName === item.name ? 'Copied ✓' : 'Copy'}
                </button>
              </div>
            </article>
          {/each}
        </div>
      </section>
    {/each}
  {/if}
</div>

<style>
  .page {
    padding: 1.5rem 2rem 3rem;
    max-width: 980px;
    width: 100%;
    display: flex;
    flex-direction: column;
    gap: 1.35rem;
  }
  .head {
    display: flex;
    align-items: flex-start;
    justify-content: space-between;
    gap: 1rem;
    flex-wrap: wrap;
  }
  h1 {
    margin: 0;
    font-size: var(--text-heading);
    font-weight: 700;
    letter-spacing: -0.025em;
  }
  h2 {
    margin: 0 0 0.65rem;
    font-size: 14.5px;
    font-weight: 600;
    color: var(--ink2);
  }
  .sub {
    margin: 0.25rem 0 0;
    color: var(--mut);
  }
  .sub code {
    color: var(--amber);
  }
  .docs-link {
    color: var(--amber);
    font-size: var(--text-sm);
    font-weight: 600;
    text-decoration: none;
  }
  .docs-link:hover {
    text-decoration: underline;
  }
  .bar {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.75rem;
    flex-wrap: wrap;
  }
  .search-in {
    flex: 1;
    min-width: 220px;
    background: var(--surf);
    border: 1px solid var(--line2);
    border-radius: 8px;
    color: var(--ink);
    padding: 0.48rem 0.78rem;
    font-size: var(--text-sm);
  }
  .search-in:focus {
    outline: none;
    border-color: var(--amber);
  }
  .seg {
    display: inline-flex;
    background: var(--bg-deep);
    border: 1px solid var(--line);
    border-radius: 8px;
    padding: 2px;
    gap: 2px;
  }
  .seg button {
    background: transparent;
    border: 0;
    color: var(--mut);
    font-size: var(--text-sm);
    font-weight: 500;
    padding: 0.34rem 0.72rem;
    border-radius: 6px;
    cursor: pointer;
  }
  .seg button.on {
    background: var(--surf);
    color: var(--ink);
    font-weight: 600;
  }
  .group {
    display: flex;
    flex-direction: column;
  }
  .cards {
    display: flex;
    flex-direction: column;
    gap: 0.65rem;
  }
  .cmd-card {
    background: var(--surf);
    border: 1px solid var(--line);
    border-radius: var(--radius);
    padding: 0.85rem 1rem;
    display: flex;
    flex-direction: column;
    gap: 0.55rem;
  }
  .ctop {
    display: flex;
    align-items: baseline;
    justify-content: space-between;
    gap: 0.75rem;
    flex-wrap: wrap;
  }
  .ctop strong {
    color: var(--ink);
    font-size: var(--text-body);
  }
  .cdesc {
    margin: 0;
    color: var(--mut);
    font-size: var(--text-sm);
  }
  .cex {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.75rem;
    background: var(--bg);
    border: 1px solid var(--line);
    border-radius: 8px;
    padding: 0.5rem 0.72rem;
  }
  .cex code {
    flex: 1;
    min-width: 0;
    color: var(--amber);
    font-size: 12.5px;
    overflow-x: auto;
    white-space: nowrap;
  }
  .copy-btn {
    flex-shrink: 0;
    background: transparent;
    color: var(--ink2);
    border: 1px solid var(--line2);
    border-radius: 6px;
    padding: 0.25rem 0.62rem;
    font-size: 12px;
    font-weight: 500;
    cursor: pointer;
  }
  .copy-btn:hover {
    border-color: var(--amber);
    color: var(--ink);
  }
  .empty {
    padding: 2rem 1rem;
    text-align: center;
    color: var(--mut);
    border: 1px solid var(--line);
    border-radius: var(--radius);
    background: var(--surf);
  }
  .sm-txt {
    font-size: 12px;
  }
  .mut {
    color: var(--mut2);
  }

  @media (max-width: 720px) {
    .page {
      padding: 1.1rem 1rem 2rem;
    }
    .cex code {
      white-space: pre-wrap;
      word-break: break-word;
    }
  }
</style>
