#!/bin/bash
# Splendor Quantum Chain — Server Setup & Build Script
# Run this once on a fresh Ubuntu 20.04/22.04 server as root or with sudo.
# Usage: curl -fsSL https://raw.githubusercontent.com/... | bash
#    OR: bash install.sh [--validator] [--rpc]

set -e

GREEN='\033[0;32m'
ORANGE='\033[0;33m'
RED='\033[0;31m'
NC='\033[0m'

# Keep the installer minimum in sync with the go directive in go.mod.
GO_VERSION="1.26.12"
GO_ARCH="linux-amd64"
SQC_DIR="$HOME/splendor-quantum-blockchain"

log() { echo -e "${GREEN}[SQC]${NC} $1"; }
warn() { echo -e "${ORANGE}[WARN]${NC} $1"; }
err() { echo -e "${RED}[ERROR]${NC} $1"; exit 1; }

# ── Parse flags ────────────────────────────────────────────────────────────────
IS_VALIDATOR=false
IS_RPC=false
IS_NEW_NETWORK=false
for arg in "$@"; do
  case $arg in
    --validator)   IS_VALIDATOR=true ;;
    --rpc)         IS_RPC=true ;;
    --new-network) IS_NEW_NETWORK=true ;;
    --help|-h)
      echo "Usage: $0 --validator [--new-network] | --rpc"
      echo "  --validator     Set up a block-producing validator node"
      echo "  --rpc           Set up an RPC (sync) node"
      echo "  --new-network   With --validator: FOUND a new chain by minting a"
      echo "                  genesis here. Without it a validator install with"
      echo "                  no /var/sqc/genesis.json refuses to invent one,"
      echo "                  because a genesis minted from this template is a"
      echo "                  different chain from the live one."
      echo ""
      echo "New-network genesis (only with --new-network):"
      echo "  SQC_CHAIN_ID        Required. The new chain's id. 'splendor-quantum-1'"
      echo "                      is the live mainnet id and is refused unless"
      echo "                      SQC_CONFIRM_MAINNET_GENESIS=yes is also set."
      echo "  SQC_GENESIS_FORKS   Optional. JSON object of rule name -> activation"
      echo "                      height, written into the genesis. Unset = none."
      echo "  SQC_GENESIS_ADDR    Optional. Override the one SQ: address that"
      echo "                      receives the entire 26B supply. Default is pinned"
      echo "                      in this script. The validator signs blocks only"
      echo "                      and receives 0 SPLD."
      exit 0 ;;
  esac
done

# ── Validate arguments EARLY — before doing any work ─────────────────────────
if [ "$IS_VALIDATOR" = false ] && [ "$IS_RPC" = false ]; then
  echo ""
  echo -e "${RED}╔══════════════════════════════════════════════════════╗${NC}"
  echo -e "${RED}║  ERROR: You must specify --validator or --rpc         ║${NC}"
  echo -e "${RED}╚══════════════════════════════════════════════════════╝${NC}"
  echo ""
  echo "Usage:"
  echo "  bash install.sh --validator    (first-time validator setup)"
  echo "  bash install.sh --rpc          (first-time RPC node setup)"
  echo ""
  echo "After install, use the 'sqc' tool:"
  echo "  sqc status                     (check node status)"
  echo "  sqc logs                       (live coloured logs)"
  echo "  sqc console                    (interactive console)"
  echo "  sqc update                     (dirty update, keeps data)"
  echo "  sqc update --clean             (clean update, wipes data)"
  echo ""
  exit 1
fi

if [ "$IS_RPC" = true ]; then
  [ "$IS_VALIDATOR" = false ] || err "choose either --validator or --rpc"
  for path in /etc/systemd/system/sqc-validator.service /var/sqc/validator.sqwallet \
    /var/sqc/wallet.pass /var/sqc/rpc-auth-token /var/sqc/data/vote-journal.json*; do
    if [ -e "$path" ] || [ -L "$path" ]; then
      err "validator files found at $path; use a separate RPC host or move the signer to a separate layout before installing"
    fi
  done
  for path in /var/sqc /var/sqc/data /var/sqc/genesis.json; do
    [ ! -L "$path" ] || err "RPC setup requires a local path, not a symlink: $path"
  done
fi

# ── Step 1: Install system dependencies ────────────────────────────────────────
log "Installing system dependencies..."
apt-get update -qq
apt-get install -y -qq \
  git curl wget gcc musl-dev \
  tmux jq ufw ca-certificates \
  build-essential 2>/dev/null | tail -3

# generate_token emits a 256-bit hex secret for the write plane. openssl is the
# common case; /dev/urandom is the fallback so this never silently produces a
# weak or empty token on a minimal image.
generate_token() {
  if command -v openssl &>/dev/null; then
    openssl rand -hex 32
  else
    head -c 32 /dev/urandom | od -An -tx1 | tr -d ' \n'
  fi
}

# write_secret_file creates an owner-only file before any secret is written.
# The unit file itself stays free of passwords and tokens.
write_secret_file() {
  local path="$1"
  local value="$2"
  local tmp
  umask 077
  tmp="$(mktemp "${path}.XXXXXX")"
  chmod 600 "$tmp"
  printf '%s\n' "$value" > "$tmp"
  mv -f "$tmp" "$path"
  chmod 600 "$path"
}

prompt_wallet_password() {
  local first second
  if [ ! -t 0 ]; then
    err "wallet password must be entered on a terminal and stored in /var/sqc/wallet.pass" >&2
  fi
  echo -e "${ORANGE}Enter a strong password for your validator wallet.${NC}" >&2
  echo -e "${ORANGE}It is stored only in /var/sqc/wallet.pass (mode 0600).${NC}" >&2
  IFS= read -r -s -p "Wallet password: " first || err "could not read the wallet password" >&2
  echo "" >&2
  IFS= read -r -s -p "Confirm wallet password: " second || err "could not read the wallet password confirmation" >&2
  echo "" >&2
  if [ -z "$first" ] || [ "$first" != "$second" ]; then
    err "wallet passwords were empty or did not match" >&2
  fi
  printf '%s' "$first"
}

# Native supply is 26 billion SPLD, minted once, to exactly one genesis
# address. The validator key is a block signer. Crediting it (or adding a
# second allocation) is how mainnet ended up at 27B against a 26B label.
GENESIS_SUPPLY="26000000000000000000000000000"
GENESIS_ADDR_DEFAULT="SQ:665f89b60e3ebb95eac3ac6c6ed89f14caa74947d64bc9300cd4609f0075fc4c"

require_sq_address() {
  local addr="$1"
  local name="$2"
  if [[ ! "$addr" =~ ^SQ:[0-9a-fA-F]{64}$ ]]; then
    err "$name must be an SQ: address (SQ: + 64 hex chars), got: ${addr:-<empty>}"
  fi
}

# Refuse a genesis document that would mint to the validator or split supply.
# Called after write and against any pre-existing /var/sqc/genesis.json.
validate_genesis_allocation() {
  local genesis_path="$1"
  local genesis_addr="$2"
  local validator="$3"
  python3 -c "
import json, sys, re
path, genesis_addr, validator = sys.argv[1], sys.argv[2], sys.argv[3]
want = '$GENESIS_SUPPLY'
g = json.load(open(path))
allocs = g.get('allocations') or []
if len(allocs) != 1:
    sys.stderr.write('genesis must have exactly one allocation (26B genesis address), found %d\n' % len(allocs))
    sys.exit(1)
addr = allocs[0].get('address', '')
bal = str(allocs[0].get('balance', ''))
supply = str(g.get('total_supply', ''))
if not re.fullmatch(r'SQ:[0-9a-fA-F]{64}', addr):
    sys.stderr.write('genesis allocation address is not a valid SQ: address: %s\n' % addr)
    sys.exit(1)
if bal != want or supply != want:
    sys.stderr.write('genesis must mint exactly 26B (total_supply and the one allocation must both be %s)\n' % want)
    sys.exit(1)
if addr.lower() == validator.lower():
    sys.stderr.write('genesis must not mint to the validator (%s). The 26B goes to the genesis address.\n' % validator)
    sys.exit(1)
if addr.lower() != genesis_addr.lower():
    sys.stderr.write('genesis address is %s but expected %s\n' % (addr, genesis_addr))
    sys.exit(1)
" "$genesis_path" "$genesis_addr" "$validator" || err "genesis.json rejected: one genesis address, 26B supply required"
}

# peer_node_pubkey_hex fetches a peer's ML-DSA-65 node identity, which is the
# value --peer-pin takes. Pinning is what turns trust-on-first-use into trust in
# a key you actually checked: without it the first host to answer at that URL
# becomes the peer this node believes for the life of the chain.
peer_node_pubkey_hex() {
  curl -fsS --max-time 15 "$1/p2p/identity" 2>/dev/null | python3 -c "
import base64, json, sys
try:
    d = json.load(sys.stdin)
except Exception:
    sys.exit(1)
pk = d.get('node_pubkey')
if not pk:
    sys.exit(1)
sys.stdout.write(base64.b64decode(pk).hex())
" 2>/dev/null
}

# ── Step 2: Install Go ─────────────────────────────────────────────────────────
install_go() {
  # Accept any toolchain at or above the minimum. Matching an exact version
  # string would downgrade a server that already has something newer.
  if command -v go &>/dev/null; then
    local have
    have="$(GOTOOLCHAIN=local go env GOVERSION 2>/dev/null | sed 's/^go//')"
    if [ -n "$have" ] && \
       [ "$(printf '%s\n%s\n' "$GO_VERSION" "$have" | sort -V | head -1)" = "$GO_VERSION" ]; then
      log "Go ${have} already installed (>= ${GO_VERSION} required)"
      return
    fi
    warn "Go ${have:-unknown} is older than the required ${GO_VERSION}; upgrading"
  fi

  log "Installing Go ${GO_VERSION}..."
  wget -q "https://go.dev/dl/go${GO_VERSION}.${GO_ARCH}.tar.gz" -O /tmp/go.tar.gz
  rm -rf /usr/local/go
  tar -C /usr/local -xzf /tmp/go.tar.gz
  rm /tmp/go.tar.gz

  # Add to current session AND permanent
  export PATH=$PATH:/usr/local/go/bin
  grep -q '/usr/local/go/bin' /root/.bashrc 2>/dev/null || \
    echo 'export PATH=$PATH:/usr/local/go/bin' >> /root/.bashrc
  grep -q '/usr/local/go/bin' /etc/profile.d/go.sh 2>/dev/null || \
    echo 'export PATH=$PATH:/usr/local/go/bin' > /etc/profile.d/go.sh

  log "Go installed: $(go version)"
}

install_go

# Ensure go is in PATH for this script
export PATH=$PATH:/usr/local/go/bin
which go || err "Go installation failed — 'go' still not found in PATH"

# ── Step 3: Clone / update repo ────────────────────────────────────────────────
if [ -d "$SQC_DIR/.git" ]; then
  log "Repo already exists — pulling latest..."
  cd "$SQC_DIR"
  git pull --rebase origin main 2>/dev/null || true
else
  log "Cloning Splendor Quantum Blockchain..."
  git clone https://github.com/Splendor-Protocol/splendor-quantum-blockchain.git "$SQC_DIR"
  cd "$SQC_DIR"
fi

cd "$SQC_DIR"

# ── Step 4: Build binaries ─────────────────────────────────────────────────────
log "Setting up Go module environment..."

# Force Go modules mode (never use GOPATH mode)
export GO111MODULE=on
export GOPATH=/root/go
export GOMODCACHE=/root/go/pkg/mod
mkdir -p "$GOPATH/pkg/mod"

# Verify go.mod exists (required for module mode)
[ -f go.mod ] || err "go.mod not found — is the repo cloned correctly?"
log "go.mod found: $(head -1 go.mod)"

# Download dependencies into module cache
log "Downloading Go module dependencies..."
go mod download
log "Dependencies downloaded ✓"

log "Building sqc-node..."
BUILD_COMMIT=$(git rev-parse HEAD)
CGO_ENABLED=1 GO111MODULE=on go build \
  -ldflags="-s -w -X github.com/splendor-protocol/splendor-quantum-blockchain/core/buildinfo.Commit=$BUILD_COMMIT" \
  -o sqc-node ./cmd/node
log "sqc-node built ✓"

log "Building sqc-wallet..."
CGO_ENABLED=1 GO111MODULE=on go build \
  -ldflags="-s -w" \
  -o sqc-wallet ./cmd/wallet
log "sqc-wallet built ✓"

chmod +x sqc-node sqc-wallet
ls -lh sqc-node sqc-wallet

# ── Step 4b: Install sqc management tool globally ─────────────────────────────
if [ -f "$SQC_DIR/sqc" ]; then
  chmod +x "$SQC_DIR/sqc"
  cp "$SQC_DIR/sqc" /usr/local/bin/sqc
  log "sqc management tool installed → /usr/local/bin/sqc"
fi

# ── Step 5: Create data directory ──────────────────────────────────────────────
mkdir -p /var/sqc/data
log "Data directory: /var/sqc/data"

# ── Step 6: Validator setup ────────────────────────────────────────────────────
setup_validator() {
  log "=== VALIDATOR SETUP ==="

  # Generate wallet if not exists. The passphrase lives in an owner-only file
  # and is never written into the systemd unit.
  local wallet_password=""
  if [ -f /var/sqc/wallet.pass ]; then
    wallet_password=$(< /var/sqc/wallet.pass)
  fi
  if [[ -z "${wallet_password//[$'\r\n']/}" ]]; then
    wallet_password=$(prompt_wallet_password) || return 1
    write_secret_file /var/sqc/wallet.pass "$wallet_password"
  else
    chmod 600 /var/sqc/wallet.pass
  fi
  if [ ! -f /var/sqc/validator.sqwallet ]; then
    log "Generating new ML-DSA-65 validator keypair..."
    ./sqc-wallet generate --out /var/sqc/validator.sqwallet --pass-file /var/sqc/wallet.pass
    chmod 600 /var/sqc/validator.sqwallet
  else
    warn "Wallet already exists at /var/sqc/validator.sqwallet — skipping generation"
    warn "If this wallet was created earlier, /var/sqc/wallet.pass must contain its current password."
  fi

  echo ""
  log "Your validator address (signer only — receives 0 SPLD):"
  VALIDATOR_ADDR=$(./sqc-wallet address --wallet /var/sqc/validator.sqwallet)
  echo "  $VALIDATOR_ADDR"
  echo ""

  GENESIS_ADDR="${SQC_GENESIS_ADDR:-$GENESIS_ADDR_DEFAULT}"
  require_sq_address "$GENESIS_ADDR" "genesis address"
  if [ "${GENESIS_ADDR,,}" = "${VALIDATOR_ADDR,,}" ]; then
    err "genesis address must not be the validator. The 26B goes to $GENESIS_ADDR_DEFAULT (or SQC_GENESIS_ADDR)."
  fi

  # Create genesis.json if not exists — but only when the operator is
  # deliberately FOUNDING a chain. A validator install with no genesis and
  # no --new-network used to mint a "splendor-quantum-1" genesis from this
  # template: the same chain id as live mainnet, a different genesis hash,
  # no fork schedule, and one allocation where the live document has two.
  # That is a new, incompatible network wearing mainnet's name. To JOIN the
  # live network as a second validator, copy its genesis.json here first
  # (curl -s https://quantum-rpc.splendor.org/genesis > /var/sqc/genesis.json)
  # and follow docs/multi-validator-local.md "Joining a running chain".
  if [ ! -f /var/sqc/genesis.json ]; then
    if [ "$IS_NEW_NETWORK" != true ]; then
      err "no /var/sqc/genesis.json and --new-network not given. To join the live network, copy its genesis first:
  curl -s https://quantum-rpc.splendor.org/genesis > /var/sqc/genesis.json
then re-run. To found a NEW chain, re-run with --new-network and SQC_CHAIN_ID set."
    fi
    if [ -z "${SQC_CHAIN_ID:-}" ]; then
      err "--new-network requires SQC_CHAIN_ID (the new chain's id)."
    fi
    if [ "$SQC_CHAIN_ID" = "splendor-quantum-1" ] && [ "${SQC_CONFIRM_MAINNET_GENESIS:-}" != "yes" ]; then
      err "SQC_CHAIN_ID=splendor-quantum-1 is the live mainnet id. Minting a new genesis under it creates a second, incompatible chain with mainnet's name. Set SQC_CONFIRM_MAINNET_GENESIS=yes only if that is really what you mean."
    fi
    FORKS_JSON=""
    if [ -n "${SQC_GENESIS_FORKS:-}" ]; then
      FORKS_COMPACT="$(printf '%s' "$SQC_GENESIS_FORKS" | tr -d '[:space:]')"
      if ! printf '%s' "$FORKS_COMPACT" | python3 -c 'import json,sys; d=json.load(sys.stdin); assert isinstance(d,dict) and all(isinstance(v,int) and v>=0 for v in d.values())' 2>/dev/null; then
        err "SQC_GENESIS_FORKS must be a JSON object of {\"upgrade\": height}, got: $SQC_GENESIS_FORKS"
      fi
      FORKS_JSON=",
  \"forks\": $FORKS_COMPACT"
    fi
    log "Creating genesis.json for NEW chain $SQC_CHAIN_ID (26B to genesis address, 0 to validator)..."
    VALIDATOR_PUBKEY=$(./sqc-wallet pubkey --wallet /var/sqc/validator.sqwallet)
    TIMESTAMP=$(date +%s)

    cat > /var/sqc/genesis.json << GENESIS
{
  "chain_id": "$SQC_CHAIN_ID",
  "network_name": "Splendor Quantum Chain ($SQC_CHAIN_ID)",
  "timestamp": $TIMESTAMP,
  "validator_pubkey_hex": "$VALIDATOR_PUBKEY",
  "allocations": [
    {
      "address": "$GENESIS_ADDR",
      "balance": "$GENESIS_SUPPLY",
      "comment": "Genesis address — 26 billion SPLD"
    }
  ],
  "total_supply": "$GENESIS_SUPPLY"$FORKS_JSON
}
GENESIS
    log "genesis.json written to /var/sqc/genesis.json"
  else
    warn "genesis.json already exists at /var/sqc/genesis.json — not overwriting"
  fi

  if [ "$IS_NEW_NETWORK" = true ]; then
    # The one-allocation, 26B, not-the-validator invariant is the rule for a
    # chain founded here. A genesis copied from a running network (a joiner)
    # carries that network's allocations as they are — mainnet's has two —
    # and is checked by the node against the chain instead.
    validate_genesis_allocation /var/sqc/genesis.json "$GENESIS_ADDR" "$VALIDATOR_ADDR"
  else
    python3 -c "import json,sys; g=json.load(open('/var/sqc/genesis.json')); print('  chain_id: %s  allocations: %d  forks: %s' % (g.get('chain_id'), len(g.get('allocations') or []), ','.join(sorted((g.get('forks') or {}).keys())) or 'none'))" \
      || err "/var/sqc/genesis.json is not valid JSON"
    log "Using the existing genesis document above (joining that chain; this node mints nothing)."
  fi

  echo ""
  echo -e "${ORANGE}IMPORTANT: Share your validator_pubkey_hex with other nodes${NC}"
  echo -e "${ORANGE}so they can verify your blocks. Your genesis.json:${NC}"
  cat /var/sqc/genesis.json | python3 -c "
import json,sys
g=json.load(sys.stdin)
pk=g['validator_pubkey_hex']
print(f'  validator_pubkey_hex: {pk[:32]}...(truncated)')
print(f'  validator_address: $VALIDATOR_ADDR  (0 SPLD)')
print(f'  genesis_address:   {g[\"allocations\"][0][\"address\"]}  (26B SPLD)')
print(f'  total_supply:      {g[\"total_supply\"]}')
"

  # A node's RPC surface carries a write plane (POST /block, /peers/announce) and
  # reveals everything the node knows. Binding it to every interface with no token
  # is how a lab node becomes a public one by accident, so the default is loopback
  # and a generated token. Put a TLS reverse proxy in front to expose it, or set
  # SQC_BIND_ADDR deliberately.
  SQC_BIND_ADDR="${SQC_BIND_ADDR:-127.0.0.1:8080}"
  local rpc_token=""
  if [ -f /var/sqc/rpc-auth-token ]; then
    rpc_token=$(< /var/sqc/rpc-auth-token)
  fi
  if [[ -z "${rpc_token//[[:space:]]/}" ]]; then
    rpc_token=$(generate_token) || err "could not generate an RPC auth token"
    [[ "$rpc_token" =~ ^[0-9a-fA-F]{64}$ ]] || err "RPC auth token generator did not return 64 hex characters"
    write_secret_file /var/sqc/rpc-auth-token "$rpc_token"
  else
    chmod 600 /var/sqc/rpc-auth-token
  fi
  GENESIS_DOC_HASH="$($SQC_DIR/sqc-node genesis-hash /var/sqc/genesis.json 2>/dev/null || true)"
  if [ -z "$GENESIS_DOC_HASH" ]; then
    err "could not compute the genesis document hash from /var/sqc/genesis.json"
    exit 1
  fi
  log "genesis document pinned: $GENESIS_DOC_HASH"

  # Create systemd service
  cat > /etc/systemd/system/sqc-validator.service << EOF
[Unit]
Description=Splendor Quantum Chain Validator Node
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=root
WorkingDirectory=$SQC_DIR
ExecStart=$SQC_DIR/sqc-node \\
    --data-dir /var/sqc/data \\
    --rpc-addr $SQC_BIND_ADDR \\
    --validator \\
    --wallet /var/sqc/validator.sqwallet \\
    --wallet-pass-file /var/sqc/wallet.pass \\
    --rpc-auth-token-file /var/sqc/rpc-auth-token \\
    --genesis /var/sqc/genesis.json \\
    --genesis-doc-hash $GENESIS_DOC_HASH \\
    --block-interval 2 \\
    --log-level info
Restart=always
RestartSec=5
NoNewPrivileges=true
PrivateTmp=true
ProtectSystem=strict
# read-only (not 'true') because the binary lives under /root; 'true' would
# make /root inaccessible and produce a 203/EXEC failure at startup.
ProtectHome=read-only
ReadWritePaths=/var/sqc
ProtectKernelTunables=true
ProtectControlGroups=true
RestrictSUIDSGID=true
LockPersonality=true
StandardOutput=journal
StandardError=journal

[Install]
WantedBy=multi-user.target
EOF

  chmod 644 /etc/systemd/system/sqc-validator.service
  log "Systemd service created: /etc/systemd/system/sqc-validator.service"
  echo ""
  echo "Wallet password: /var/sqc/wallet.pass (mode 0600)"
  echo "Write-plane token: /var/sqc/rpc-auth-token (mode 0600)"
  echo "Neither secret is stored in the unit file."
  echo "Existing units that still contain SQC_WALLET_PASS or SQC_RPC_AUTH_TOKEN"
  echo "should drop those Environment lines and rotate any secret that was readable."
  echo ""
  echo "Then start the validator:"
  echo "  systemctl daemon-reload"
  echo "  systemctl enable sqc-validator"
  echo "  systemctl start sqc-validator"
  echo "  journalctl -u sqc-validator -f"
}

# ── Step 7: RPC node setup ─────────────────────────────────────────────────────
setup_rpc() (
  log "=== RPC NODE SETUP ==="
  echo ""
  echo -e "${ORANGE}The RPC node does NOT generate its own genesis.json.${NC}"
  echo -e "${ORANGE}It syncs the chain (including the genesis block) from the validator peer.${NC}"
  echo -e "${ORANGE}You need: the validator's public IP and its RPC port (default: 8080).${NC}"
  echo ""

  if ! id sqc >/dev/null 2>&1; then
    useradd --system --home /var/sqc --shell /usr/sbin/nologin sqc
  fi
  # The RPC user may traverse the directory for the genesis document but
  # may only write inside its chain data directory.
  install -d -o root -g sqc -m 750 /var/sqc

  # Prompt for validator URL
  echo -e "${ORANGE}Enter the validator node's RPC URL (e.g. http://1.2.3.4:8080):${NC}"
  read -r VALIDATOR_URL
  VALIDATOR_URL=${VALIDATOR_URL:-"http://VALIDATOR_IP:8080"}

  # An installed genesis is kept unless the operator supplies a replacement.
  echo ""
  echo -e "${ORANGE}[OPTIONAL] Paste the genesis.json content from your validator server on one line.${NC}"
  echo -e "${ORANGE}Press ENTER to keep the installed genesis or download it if absent:${NC}"
  IFS= read -r supplied_genesis

  # An RPC node has to authenticate two things it cannot see: which chain this is,
  # and which peer it is talking to. Fetch the peer's identity now and pin it --
  # trust-on-first-use means whoever answers first at that URL owns this node's
  # view of the chain for good.
  SQC_BIND_ADDR="${SQC_BIND_ADDR:-127.0.0.1:8080}"
  PEER_PIN="$(peer_node_pubkey_hex "$VALIDATOR_URL" || true)"
  if [ -z "$PEER_PIN" ]; then
    err "could not read the node identity of $VALIDATOR_URL"
    echo "  Tried: GET $VALIDATOR_URL/p2p/identity" >&2
    echo "  An RPC node installed without a peer pin trusts whatever answers at that" >&2
    echo "  URL, so this install stops rather than writing an unpinned unit. Check the" >&2
    echo "  validator is reachable, then re-run." >&2
    exit 1
  fi
  log "peer identity pinned: ${PEER_PIN:0:16}..."

  # Stage new content in the final directory so only a validated document is
  # installed. A failed transfer or paste leaves an existing genesis intact.
  genesis_file=/var/sqc/genesis.json
  genesis_candidate=""
  trap 'if [ -n "$genesis_candidate" ]; then rm -f -- "$genesis_candidate"; fi' EXIT
  if [ -n "$supplied_genesis" ] || [ ! -f "$genesis_file" ]; then
    genesis_candidate=$(mktemp /var/sqc/.genesis.XXXXXX)
    if [ -n "$supplied_genesis" ]; then
      printf '%s\n' "$supplied_genesis" > "$genesis_candidate"
    else
      log "Fetching genesis.json from validator peer..."
      curl -fsSL --max-time 15 "$VALIDATOR_URL/genesis" -o "$genesis_candidate" ||
        err "could not fetch genesis.json from $VALIDATOR_URL/genesis and no local copy exists"
    fi
    genesis_file=$genesis_candidate
  fi

  GENESIS_DOC_HASH="$("$SQC_DIR/sqc-node" genesis-hash "$genesis_file")" ||
    err "could not validate the genesis document"
  [ -n "$GENESIS_DOC_HASH" ] || err "could not compute the genesis document hash"
  log "genesis document pinned: $GENESIS_DOC_HASH"

  # A full node authenticates every block against the validator's ML-DSA-65 key.
  # It does NOT learn that key from --genesis: the flag credits allocations only.
  # Without --validator-pubkey-hex (or --genesis-hash to bootstrap it from block 0)
  # the node starts, stays up, and never syncs -- "this node cannot authenticate
  # any block". The key is already in the genesis document, so read it from there.
  VALIDATOR_PK="$(python3 -c '
import json, sys
with open(sys.argv[1]) as genesis:
    print(json.load(genesis).get("validator_pubkey_hex") or "")
' "$genesis_file")" || err "could not read validator_pubkey_hex from the genesis document"
  [ -n "$VALIDATOR_PK" ] || err "no validator_pubkey_hex in the genesis document"
  chown root:sqc "$genesis_file"
  chmod 640 "$genesis_file"
  if [ -n "$genesis_candidate" ]; then
    mv -fT -- "$genesis_candidate" /var/sqc/genesis.json
    genesis_candidate=""
    log "genesis.json installed at /var/sqc/genesis.json"
  fi
  log "validator key pinned: ${VALIDATOR_PK:0:16}..."

  install -d -m 755 /opt/sqc
  install -m 755 "$SQC_DIR/sqc-node" /opt/sqc/sqc-node
  chown -hR sqc:sqc /var/sqc/data
  chmod 750 /var/sqc/data

  cat > /etc/systemd/system/sqc-rpc.service << EOF
[Unit]
Description=Splendor Quantum Chain RPC Node
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=sqc
Group=sqc
WorkingDirectory=/opt/sqc
ExecStart=/opt/sqc/sqc-node \\
    --data-dir /var/sqc/data \\
    --rpc-addr $SQC_BIND_ADDR \\
    --peer $VALIDATOR_URL \\
    --peer-pin $VALIDATOR_URL=$PEER_PIN \\
    --require-peer-pins \\
    --validator-pubkey-hex $VALIDATOR_PK \\
    --genesis /var/sqc/genesis.json \\
    --genesis-doc-hash $GENESIS_DOC_HASH \\
    --log-level info
Restart=always
RestartSec=5
NoNewPrivileges=true
PrivateTmp=true
ProtectSystem=strict
ProtectHome=true
ReadWritePaths=/var/sqc/data
ProtectKernelTunables=true
ProtectControlGroups=true
RestrictSUIDSGID=true
LockPersonality=true
StandardOutput=journal
StandardError=journal

[Install]
WantedBy=multi-user.target
EOF

  chmod 644 /etc/systemd/system/sqc-rpc.service
  log "Systemd service created: /etc/systemd/system/sqc-rpc.service"
  echo "Existing RPC installs: restart sqc-rpc after reloading the unit below."
  echo ""
  echo -e "${GREEN}Summary for RPC node:${NC}"
  echo "  • No .sqwallet needed (RPC nodes don't sign blocks)"
  echo "  • genesis.json is required at /var/sqc/genesis.json (fetched from the validator when absent)"
  echo "  • The service runs as the dedicated sqc user"
  echo "  • Validator peer: $VALIDATOR_URL"
  echo ""
  echo "Start the RPC node:"
  echo "  systemctl daemon-reload"
  echo "  systemctl enable sqc-rpc"
  echo "  systemctl start sqc-rpc"
  echo "  journalctl -u sqc-rpc -f"
  echo ""
  echo "Verify sync after starting:"
  echo "  curl http://localhost:8080/sync"
  echo "  # {\"is_syncing\":false,\"local_height\":N,\"best_height\":N,\"peer_count\":1}"
)

# ── Step 8: Firewall ───────────────────────────────────────────────────────────
setup_firewall() {
  log "Configuring UFW firewall..."
  ufw --force enable 2>/dev/null || true
  ufw allow 22/tcp   comment 'SSH' 2>/dev/null || true
  # 8080 is NOT opened. The node binds loopback by default and P2P shares that
  # same port -- there is no separate P2P listener -- so opening either published
  # the write plane to the internet while looking like ordinary firewall setup.
  # To serve RPC publicly, terminate TLS in a reverse proxy on 443 and forward to
  # 127.0.0.1:8080; the node's own token still gates the write plane.
  ufw allow 443/tcp  comment 'HTTPS reverse proxy to SQC RPC' 2>/dev/null || true
  # Restrict metrics to localhost only
  ufw allow from 127.0.0.1 to any port 9100 comment 'SQC Metrics' 2>/dev/null || true
  log "Firewall configured"
}

# ── Validate arguments — MUST have --validator or --rpc ───────────────────────
if [ "$IS_VALIDATOR" = false ] && [ "$IS_RPC" = false ]; then
  echo ""
  echo -e "${RED}╔══════════════════════════════════════════════════════╗${NC}"
  echo -e "${RED}║  ERROR: You must specify --validator or --rpc         ║${NC}"
  echo -e "${RED}╚══════════════════════════════════════════════════════╝${NC}"
  echo ""
  echo -e "${ORANGE}Usage:${NC}"
  echo "  bash install.sh --validator    Set up a block-producing validator"
  echo "  bash install.sh --rpc          Set up an RPC (sync) node"
  echo ""
  echo -e "${ORANGE}Or use the sqc management tool:${NC}"
  echo "  sqc install --validator"
  echo "  sqc install --rpc"
  echo "  sqc update             (dirty update, preserves chain data)"
  echo "  sqc update --clean     (clean update, wipes data)"
  echo ""
  exit 1
fi

# ── Run selected setup ──────────────────────────────────────────────────────────
setup_firewall

if [ "$IS_VALIDATOR" = true ]; then
  setup_validator
elif [ "$IS_RPC" = true ]; then
  setup_rpc
fi

echo ""
log "=== DONE ==="
echo ""
echo -e "${GREEN}Quick verification:${NC}"
echo "  ./sqc-wallet --help"
echo "  ./sqc-node --help"
echo ""
echo -e "${GREEN}After starting, test:${NC}"
echo "  curl http://localhost:8080/healthz"
echo "  curl http://localhost:8080/status"
