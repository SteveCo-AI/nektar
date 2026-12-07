#!/usr/bin/env sh
# nektar v0.1 zero-Docker native installer (macOS & Linux):
#   curl -fsSL https://nektar.run/install.sh | sh
#   curl -fsSL https://nektar.run/install.sh | sh -s -- --mainnet --confirm I_UNDERSTAND
#   curl -fsSL https://nektar.run/install.sh | sh -s -- --no-up
set -eu

BIN_DIR="${NEKTAR_BIN_DIR:-$HOME/.local/bin}"
DO_UP=1
EXPLICIT_UP=0
DO_DOCK=0
DO_EMBED=0
USE_MAINNET=0
MAINNET_CONFIRM="${NEKTAR_MAINNET_CONFIRM:-}"
WALLET_MODE="${NEKTAR_WALLET:-}"
INSTALL_SERVICE=0

while [ "$#" -gt 0 ]; do
  case "$1" in
    --up|--start) DO_UP=1; EXPLICIT_UP=1 ;;
    --no-up|--binary-only) DO_UP=0 ;;
    --dock) DO_DOCK=1 ;;
    --embed) DO_EMBED=1 ;;
    --native) ;;
    --mainnet|--main) USE_MAINNET=1 ;;
    --wallet)
      shift
      WALLET_MODE="${1:-}"
      ;;
    --wallet=*)
      WALLET_MODE="${1#--wallet=}"
      ;;
    --confirm)
      shift
      MAINNET_CONFIRM="${1:-}"
      ;;
    --confirm=*)
      MAINNET_CONFIRM="${1#--confirm=}"
      ;;
    --install-service) INSTALL_SERVICE=1 ;;
    -h|--help)
      printf 'Usage: install.sh [--no-up] [--embed] [--mainnet --confirm I_UNDERSTAND] [--install-service] [--dock]\n'
      printf '  default:           downloads the single static Go binary (~27 MB), starts nektar up, auto-docks AI apps & verifies a Receipt\n'
      printf '  --no-up:           install the binary only without starting the daemon\n'
      printf '  --embed:           also pull & activate local private-safe multilingual bge-m3 embeddings (via Ollama)\n'
      printf '  --mainnet:         boot on BSV Mainnet (isolated ~/.nektar/main; requires --confirm I_UNDERSTAND)\n'
      printf '  --install-service: also install login autostart service (launchd / systemd --user)\n'
      printf '  --dock:            auto-detect & wire AI apps without starting the daemon\n'
      exit 0
      ;;
  esac
  shift
done

if [ "$DO_DOCK" = "1" ] && [ "$EXPLICIT_UP" = "0" ]; then
  DO_UP=0
fi

if [ "$USE_MAINNET" = "1" ] && [ "$MAINNET_CONFIRM" != "I_UNDERSTAND" ]; then
  printf 'ERROR: --mainnet spends REAL BSV and requires explicit --confirm I_UNDERSTAND (or NEKTAR_MAINNET_CONFIRM=I_UNDERSTAND).\n' >&2
  exit 2
fi

# Detect Windows POSIX shells (Git Bash / MSYS2 / MINGW / Cygwin) and delegate cleanly to the native Windows installer.
case "$(uname -s)" in
  MINGW*|MSYS*|CYGWIN*)
    printf '\n== Windows environment (%s) detected — launching native PowerShell installer ==\n' "$(uname -s)"
    ps_tmp="$(mktemp "${TMPDIR:-/tmp}/nektar-install.XXXXXX.ps1")"
    trap 'rm -f "$ps_tmp"' EXIT
    curl -fsSL https://nektar.run/install.ps1 -o "$ps_tmp"
    if command -v cygpath >/dev/null 2>&1; then
      ps_win="$(cygpath -w "$ps_tmp")"
    else
      ps_win="$ps_tmp"
    fi
    set -- -NoProfile -ExecutionPolicy Bypass -File "$ps_win"
    if [ "$DO_UP" = "0" ]; then
      set -- "$@" -NoUp
    elif [ "$EXPLICIT_UP" = "1" ]; then
      set -- "$@" -Up
    fi
    [ "$DO_DOCK" = "1" ] && set -- "$@" -Dock
    [ "$DO_EMBED" = "1" ] && set -- "$@" -Embed
    if [ "$USE_MAINNET" = "1" ]; then
      set -- "$@" -Mainnet -Confirm "$MAINNET_CONFIRM"
    fi
    [ -n "$WALLET_MODE" ] && set -- "$@" -Wallet "$WALLET_MODE"
    [ "$INSTALL_SERVICE" = "1" ] && set -- "$@" -InstallService
    if command -v pwsh.exe >/dev/null 2>&1; then
      pwsh.exe "$@"
    elif command -v powershell.exe >/dev/null 2>&1; then
      powershell.exe "$@"
    else
      printf 'ERROR: neither powershell.exe nor pwsh.exe found in PATH.\n' >&2
      exit 1
    fi
    # Install a Git Bash shim in ~/.local/bin/nektar so `nektar` works smoothly from POSIX shells too.
    win_exe="${NEKTAR_BIN_DIR:-${LOCALAPPDATA:-$HOME/AppData/Local}/nektar}/nektar.exe"
    if command -v cygpath >/dev/null 2>&1; then
      win_exe_posix="$(cygpath -u "$win_exe")"
    else
      win_exe_posix="$win_exe"
    fi
    mkdir -p "$BIN_DIR"
    cat > "$BIN_DIR/nektar" <<EOF
#!/usr/bin/env sh
exec "$win_exe_posix" "\$@"
EOF
    chmod 755 "$BIN_DIR/nektar" 2>/dev/null || true
    case ":${PATH}:" in
      *":${BIN_DIR}:"*) ;;
      *)
        printf '\nNote: open a new Git Bash terminal or run:\n  export PATH="%s:$PATH"\n  (or invoke directly: "%s")\n' "$BIN_DIR" "$win_exe_posix"
        ;;
    esac
    exit 0
    ;;
esac

mkdir -p "$BIN_DIR"

printf '\n== nektar v0.1 install (native single static Go binary — zero Docker, zero Node.js) ==\n'
os="$(uname -s | tr '[:upper:]' '[:lower:]')"
arch="$(uname -m)"
case "${os}-${arch}" in
  linux-x86_64|linux-amd64) asset="nektar-linux-amd64.tar.gz" ;;
  linux-aarch64|linux-arm64) asset="nektar-linux-arm64.tar.gz" ;;
  darwin-arm64|darwin-aarch64) asset="nektar-darwin-arm64.tar.gz" ;;
  darwin-x86_64|darwin-amd64) asset="nektar-darwin-amd64.tar.gz" ;;
  *)
    printf 'No prebuilt binary for %s-%s — build from source with `go build -o %s/nektar ./cmd/nektar`.\n' "$os" "$arch" "$BIN_DIR" >&2
    exit 1
    ;;
esac
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
base_dl="https://github.com/kryptokrates/nektar/releases/latest/download"
printf -- '-- downloading %s and SHA256SUMS from latest GitHub release\n' "$asset"
curl -fsSL "$base_dl/$asset" -o "$tmp/$asset"
if ! curl -fsSL "$base_dl/SHA256SUMS" -o "$tmp/SHA256SUMS"; then
  printf 'ERROR: failed to download SHA256SUMS — refusing unverified binary\n' >&2
  exit 1
fi
want_sum="$(awk -v f="$asset" '$2 == f || $2 == ("*" f) { print $1; exit }' "$tmp/SHA256SUMS")"
if [ -z "$want_sum" ]; then
  printf 'ERROR: %s missing from SHA256SUMS — refusing unverified binary\n' "$asset" >&2
  exit 1
fi
if command -v sha256sum >/dev/null 2>&1; then
  got_sum="$(sha256sum "$tmp/$asset" | awk '{print $1}')"
elif command -v shasum >/dev/null 2>&1; then
  got_sum="$(shasum -a 256 "$tmp/$asset" | awk '{print $1}')"
else
  printf 'ERROR: neither sha256sum nor shasum is installed — cannot verify binary integrity\n' >&2
  exit 1
fi
if [ "$got_sum" != "$want_sum" ]; then
  printf 'ERROR: SHA-256 mismatch for %s (got %s, want %s)\n' "$asset" "$got_sum" "$want_sum" >&2
  exit 1
fi
printf '✓ verified SHA-256 checksum for %s\n' "$asset"
tar -xzf "$tmp/$asset" -C "$tmp"
chmod 755 "$tmp/nektar"
if curl -fsSL "$base_dl/SHA256SUMS.ed25519" -o "$tmp/SHA256SUMS.ed25519" 2>/dev/null; then
  "$tmp/nektar" version --verify-sums "$tmp/SHA256SUMS" "$tmp/SHA256SUMS.ed25519"
elif [ "${NEKTAR_REQUIRE_RELEASE_SIG:-0}" = "1" ]; then
  printf 'ERROR: SHA256SUMS.ed25519 missing and NEKTAR_REQUIRE_RELEASE_SIG=1\n' >&2
  exit 1
fi
if [ -x "$BIN_DIR/nektar" ]; then
  # Stop any running background daemon so reinstalling never leaves an old binary/UI bound to :18420/:18430.
  "$BIN_DIR/nektar" down --network testnet >/dev/null 2>&1 || "$BIN_DIR/nektar" stop --network testnet >/dev/null 2>&1 || true
  "$BIN_DIR/nektar" down --network main >/dev/null 2>&1 || "$BIN_DIR/nektar" stop --network main >/dev/null 2>&1 || true
fi
install -m 755 "$tmp/nektar" "$BIN_DIR/nektar"
ver_line="$("$BIN_DIR/nektar" version 2>/dev/null | head -n 1 || true)"
if [ -n "$ver_line" ]; then
  printf '✓ installed native %s → %s/nektar\n' "$ver_line" "$BIN_DIR"
else
  printf '✓ installed native nektar v0.1 → %s/nektar\n' "$BIN_DIR"
fi

persist_path() {
  rc_file="$1"
  [ -n "$rc_file" ] || return 0
  if [ -f "$rc_file" ] && grep -F "$BIN_DIR" "$rc_file" >/dev/null 2>&1; then
    return 0
  fi
  printf '\n# Added by nektar installer\nexport PATH="%s:$PATH"\n' "$BIN_DIR" >> "$rc_file" 2>/dev/null || return 0
  printf '✓ added %s to PATH in %s\n' "$BIN_DIR" "$rc_file"
}

PATH_UPDATED=0
case ":${PATH}:" in
  *":${BIN_DIR}:"*) ;;
  *)
    PATH="$BIN_DIR:$PATH"
    export PATH
    PATH_UPDATED=1
    user_shell="$(basename "${SHELL:-sh}")"
    case "$user_shell" in
      zsh) persist_path "$HOME/.zshrc" ;;
      bash)
        if [ -f "$HOME/.bashrc" ]; then
          persist_path "$HOME/.bashrc"
        else
          persist_path "$HOME/.profile"
        fi
        ;;
      *) persist_path "$HOME/.profile" ;;
    esac
    ;;
esac

if [ "$DO_UP" = "1" ]; then
  set -- up
  if [ "$USE_MAINNET" = "1" ]; then
    if [ "$MAINNET_CONFIRM" != "I_UNDERSTAND" ]; then
      printf 'ERROR: --mainnet spends REAL BSV and requires explicit --confirm I_UNDERSTAND (or NEKTAR_MAINNET_CONFIRM=I_UNDERSTAND).\n' >&2
      exit 2
    fi
    set -- "$@" --network main --confirm "$MAINNET_CONFIRM"
  fi
  if [ -n "$WALLET_MODE" ]; then
    set -- "$@" --wallet "$WALLET_MODE"
  fi
  if [ "$INSTALL_SERVICE" = "1" ]; then
    set -- "$@" --install-service
  fi
  "$BIN_DIR/nektar" "$@"
  if [ "$DO_EMBED" = "1" ]; then
    "$BIN_DIR/nektar" mem embed setup || true
  fi
elif [ "$DO_EMBED" = "1" ]; then
  "$BIN_DIR/nektar" mem embed setup
elif [ "$DO_DOCK" = "1" ]; then
  "$BIN_DIR/nektar" dock auto
else
  printf '\nNext:\n'
  printf '  nektar up                                  # start Testnet daemon (:18430), auto-dock AI apps & open Dashboard\n'
  printf '  nektar up --mainnet --confirm I_UNDERSTAND # start BSV Mainnet daemon (:18420, isolated ~/.nektar/main)\n\n'
fi

if [ "$PATH_UPDATED" = "1" ]; then
  if [ -d /usr/local/bin ] && [ -w /usr/local/bin ] && [ "$BIN_DIR" != "/usr/local/bin" ]; then
    ln -sf "$BIN_DIR/nektar" /usr/local/bin/nektar 2>/dev/null && PATH_UPDATED=0 || true
  fi
fi

if [ "$PATH_UPDATED" = "1" ]; then
  printf 'Note: to run `nektar` in this terminal immediately, run:\n  export PATH="%s:$PATH"\n\n' "$BIN_DIR"
fi
