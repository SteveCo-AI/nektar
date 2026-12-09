import { spawn } from 'node:child_process'
import fs from 'node:fs'
import os from 'node:os'
import path from 'node:path'
import { fileURLToPath } from 'node:url'

const __dirname = path.dirname(fileURLToPath(import.meta.url))
const repoRoot = path.resolve(__dirname, '..', '..')
const port = process.env.NEKTAR_E2E_PORT || '19530'
const listenAddr = `127.0.0.1:${port}`

const binCandidates = [
  ...(process.env.NEKTAR_BIN ? [path.resolve(process.env.NEKTAR_BIN)] : []),
  ...(process.platform === 'win32'
    ? [path.join(repoRoot, 'nektar.exe'), path.join(repoRoot, 'nektar')]
    : [path.join(repoRoot, 'nektar'), path.join(repoRoot, 'nektar.exe')])
]

const binPath = binCandidates.find((p) => fs.existsSync(p))
if (!binPath) {
  console.error(`nektar binary not found. Checked: ${binCandidates.join(', ')}`)
  console.error('Build first with: go build -o nektar.exe ./cmd/nektar (Windows) or go build -o nektar ./cmd/nektar')
  process.exit(1)
}

const dataDir = fs.mkdtempSync(path.join(os.tmpdir(), 'nektar-e2e-'))
const backupDir = path.join(dataDir, 'backups')
fs.mkdirSync(backupDir, { recursive: true })
const child = spawn(
  binPath,
  [
    'serve',
    '--network', 'memory',
    '--ephemeral',
    '--enable-market',
    '--listen', listenAddr,
    '--data-dir', dataDir
  ],
  {
    cwd: dataDir,
    stdio: 'inherit',
    env: {
      ...process.env,
      NEKTAR_ISOLATED_DAEMON: '1',
      NEKTAR_NO_AUTO_WATCH: '1',
      NEKTAR_BACKUP_DIR: backupDir
    }
  }
)

let cleaned = false
function cleanup(sig) {
  if (cleaned) return
  cleaned = true
  try {
    child.kill(sig || 'SIGTERM')
  } catch {}
  setTimeout(() => {
    try {
      fs.rmSync(dataDir, { recursive: true, force: true })
    } catch {}
    process.exit(0)
  }, 300)
}

process.on('SIGINT', () => cleanup('SIGINT'))
process.on('SIGTERM', () => cleanup('SIGTERM'))
child.on('exit', (code) => {
  try {
    fs.rmSync(dataDir, { recursive: true, force: true })
  } catch {}
  process.exit(code ?? 0)
})
