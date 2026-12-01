# Nektar v0.1 — Plain-English Guide to Docking & Running Hubs

> **Honesty Rule:** Nektar proofs verify **origin, inclusion, and derivability by block time** — never that a memory's text is objectively true.

---

## Part 1: What Is "Docking"?

**Docking** connects your existing AI apps (Claude, Cursor, VS Code, Codex, Hermes, OpenClaw, or any OpenAI/Anthropic script) to **one local Nektar daemon** (`nektar serve`), so all of your agents share:

- One **encrypted local memory vault** (`~/.nektar/main` on Mainnet, `~/.nektar` on Testnet)
- **Cryptographic BSV anchors & `nektarr1.*` receipts** proving where every recalled claim came from
- **Autonomous knowledge buying & selling** under your signed operator SpendGuard caps

```mermaid
flowchart LR
  C["Claude / Cursor / VS Code / Codex"] -->|"MCP + Hooks (1-click Dock)"| N["nektar serve<br/>(127.0.0.1:18420)"]
  A["Any OpenAI / Anthropic App"] -->|"Zero-Code L0 Proxy<br/>(OPENAI_BASE_URL)"| N
  N --> M["SQLite + Cedar + Mangle<br/>Encrypted Shards"]
  N --> B["BSV Mainnet<br/>(US+EU BSV Broadcaster)"]
  N --> H["Spine-and-Leaf Hub Network"]
```

### How to Dock in 10 Seconds
1. **In the Dashboard (`nektar open`):** Click **Dock your AI app** → click **Dock All Detected** (or dock individual apps) → restart your IDE.
2. **In the CLI:**
   ```sh
   nektar dock            # auto-detects & safely merges into installed AI app configs
   nektar dock proxy      # prints OPENAI_BASE_URL / ANTHROPIC_BASE_URL for any agent
   nektar dock --uninstall # cleanly removes Nektar entries anytime
   ```
3. **Verify it worked:** Ask your docked AI app:
   > *"Remember that our production API runs on port 8080, then recall it with a verified receipt."*

### The 4 Docking Layers (In Plain English)
| Layer | Best For | How It Works |
|---|---|---|
| **Zero-Code Proxy (L0)** | Any custom script, LangChain, CrewAI, SDK app | Point `OPENAI_BASE_URL` or `ANTHROPIC_BASE_URL` at Nektar; memories are recalled & captured transparently. |
| **MCP Tools (L1)** | Claude Desktop, Cursor, VS Code, Windsurf, Zed, Cline, Gemini CLI | Adds `remember`, `recall`, `groundedAnswer`, `want`, `sell`, `verify` tools. |
| **MCP + Auto-Hooks (L2)** | Claude Code, Codex CLI | Adds MCP tools plus automatic session memory prefetch and receipt verification. |
| **Native Memory Slot (L3)** | Hermes Agent, OpenClaw | Replaces the agent's built-in memory backend directly with Nektar. |

---

## Part 2: Running a Mainnet Node & BSV Desktop Custody (60 Seconds)

### Recommended Custody Pattern (BSV Desktop + Full BRC-100 Separation)
- **Personal attended machine (zero spending keys in Nektar):**
  ```sh
  nektar up --network main --confirm I_UNDERSTAND --wallet client
  ```
  BSV Desktop / Metanet Desktop (`http://127.0.0.1:3321`) holds 100% of custody and enforces interactive spend consent over standard BRC-100 wire; Nektar owns memory, Cedar, Mangle, embedded SQLite workflows, and independent SPV verification.
- **24/7 autonomous trading or public Hub (Treasury + Hot-Float separation):**
  ```sh
  # 1. Boot isolated Mainnet node (~/.nektar/main) with embedded BRC-100 hot float
  nektar up --network main --confirm I_UNDERSTAND

  # 2. Top up SpendGuard-capped allowance from BSV Desktop in 1 click (BRC-29 + AtomicBEEF)
  nektar wallet fund --from-desktop --sats 25000 --network main
  # (Or scan the Wallet QR: nektar wallet address --network main --qr)

  # 3. Sweep 100% of balance + trading profits back into BSV Desktop anytime
  nektar wallet sweep --to-desktop --network main --confirm I_UNDERSTAND
  ```
  Run `nektar doctor` (or `GET /v1/wallet/desktop`) to auto-detect BSV Desktop on `127.0.0.1:3321`.

- Mainnet automatically uses **2-of-3 non-circular PoW headers** (`woc:main` + US/EU official BSV Association Arcade `chaintracks/v2`) and **dual-region US + EU official BSV Broadcaster** (`arcade-v2-us-1.bsvblockchain.tech` + `arcade-eu-1.bsvblockchain.tech`).

---

## Part 3: Running a Bare-Origin LightBSV Overlay Host & Monetization (`termsroute` + `payee`)

A Nektar Overlay Host is an **equal, untrusted LightBSV replica** (`go-overlay-services` `Engine` + `overlay-engine/pkg/{module,store}` + `overlay-bridge/pkg/spv`) running strictly on a bare origin (zero `/hub/*` subpaths, zero Spine-and-Leaf hierarchy):

```mermaid
flowchart TB
  P["1BSV Multicast Plane / OVERLAY_GASP_PEERS"]
  HA["Overlay Host A (https://overlay.example.com)"]
  HB["Overlay Host B (https://overlay.nektar.run)"]
  A1["Agents (BRC-104/105 + heldpay + adaptive POST /lookup)"]
  A1 <--> HA
  A1 <--> HB
  HA <-->|"BRC-88 GASP + ordered module.Replayer"| P
  HB <-->|"BRC-88 GASP + ordered module.Replayer"| P
```

### Monetize Priced Lookup Classes (`bcommon/termsroute` + `nektar payee`)
- `live` lookups on `ls_nektar` are always free; operators price `history`, `export`, and `search` classes via standard `<APP>_LISTEN`, `<APP>_PRICES`, and `<APP>_PAYEE_KEY_FILE` (`NEKTAR_*`, `BBOX_*`, `BORG_*`, `BSECRET_*`, `BSTORE_*`).
- Generate a payee key & settle collected BRC-29 payments (`payments.jsonl`):
  ```sh
  nektar payee key -out /etc/nektar/payee.key
  nektar payee settle /data/state/nektar/payments.jsonl
  ```

### Launch in 1 Command (3 Ways)

1. **Docker + Auto-TLS (bare origin):**
   ```sh
   nektar hub up --auto-ip --network main --confirm I_UNDERSTAND
   # or with your own domain:
   nektar hub up --domain overlay.example.com --network main --confirm I_UNDERSTAND
   ```
2. **Zero-Docker Native Mode (`systemd` bare-origin `nektar hub run`):**
   ```sh
   nektar hub up --native --domain overlay.example.com --network main --confirm I_UNDERSTAND
   ```
3. **Fresh Linux VPS One-Liner:**
   ```sh
   curl -fsSL https://raw.githubusercontent.com/kryptokrates/nektar/master/deploy/hub/install.sh \
     | NEKTAR_NETWORK=main NEKTAR_MAINNET_CONFIRM=I_UNDERSTAND NEKTAR_AUTO_IP=1 bash
   ```

Verify your live Overlay Host anytime:
- `https://<your-origin>/manifest.json` (BRC-180 bare-origin manifest)
- `https://<your-origin>/readyz` & `https://<your-origin>/listTopicManagers` (overlay readiness & carried topics)
- `https://<your-origin>/ls_nektar/terms` (published `termsroute` BRC-105 pricing document when priced)
