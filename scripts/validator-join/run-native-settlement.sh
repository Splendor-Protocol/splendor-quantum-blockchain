#!/usr/bin/env bash
# Four local validators, a normal asset issuer, and one rolling restart.
set -euo pipefail
umask 077
REPO=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
source "$REPO/scripts/validator-join/lib.sh"
LAB=$(mktemp -d "${TMPDIR:-/tmp}/sq-native-validators.XXXXXXXX")
export LAB BIN="$LAB/bin" BLOCK_INTERVAL=1 TREASURY=A
mkdir -p "$BIN" "$LAB"/{run,logs}
trap 'for label in A B C D F G; do node_stop "$label"; done' EXIT
WALLET_PASS=$(openssl rand -hex 24)
printf '%s' "$WALLET_PASS" >"$LAB/run/wallet.pass"
TOKEN=$(openssl rand -hex 24)
export CHAIN_ID="splendor-quantum-local-${LAB##*.}"
CHAIN_ID=$(printf '%s' "$CHAIN_ID" | tr '[:upper:]' '[:lower:]')
base=$(pick_port_base "${PORT_BASE:-35470}" 6)
PORT_A=$base PORT_B=$((base+1)) PORT_C=$((base+2)) PORT_D=$((base+3)) PORT_F=$((base+4)) PORT_G=$((base+5))
node_url() { local v="PORT_$1"; printf 'http://127.0.0.1:%s' "${!v}"; }
echo "Local evidence directory $LAB"
cd "$REPO"
for pkg in node wallet sqc-modcall sqc-solc; do
    name="sqc-${pkg#sqc-}"
    go build -o "$BIN/$name" "./cmd/$pkg"
done
for name in A B C D; do wallet_new "$name"; done
export GENESIS_KEY=$(wallet_pubkey A) TREASURY_ADDR=$(wallet_addr A)
python3 - <<'PY'
import os, json, pathlib
forks = "module_revert_v1 qrc20_v2 validators_v1 multi_validator modules_v2 validators_admission_v1 bft_rounds_v1 qc_round_v1 vm_revert_v1 vm_gas_v1 vm_call_v1 vm_native_assets_v1 receipt_root_v1".split()
total = str(26000000000 * 10**18)
g = dict(chain_id=os.environ["CHAIN_ID"], network_name="Local native asset validation", timestamp=1741545600,
         validator_pubkey_hex=os.environ["GENESIS_KEY"], allocations=[dict(address=os.environ["TREASURY_ADDR"], balance=total)],
         total_supply=total, forks=dict.fromkeys(forks,1))
(pathlib.Path(os.environ["LAB"])/"genesis.json").write_text(json.dumps(g))
PY
flags=(--genesis "$LAB/genesis.json" --genesis-doc-hash "$("$BIN/sqc-node" genesis-hash "$LAB/genesis.json")")
start_member() {
    local name="$1" port="PORT_$1" member
    shift
    local -a peers=()
    for member in "$@"; do peers+=(--peer "$(node_url "$member")"); done
    node_start "$name" "${!port}" --validator "${flags[@]}" --wallet "$LAB/keys/$name.sqwallet" --wallet-pass-file "$LAB/run/wallet.pass" "${peers[@]}"
}
test_genesis_block() { [[ $(hex32 "$1/block/0" "d['hash']" 2>/dev/null) == "$2" ]]; }
url=$(node_url A)
start_member A
wait_for 60 'genesis is producing' height_at_least "$url" 3
genesis=$(hex32 "$url/block/0" "d['hash']")
flags+=(--genesis-hash "$genesis" --validator-pubkey-hex "$GENESIS_KEY")
register A "$url" >"$LAB/logs/registration-A.txt"
wait_for 60 'genesis validator registered' set_size_is "$url" 1
active=(A)
for name in B C D; do
    addr=$(wallet_addr "$name")
    fund "$addr" 6000 "$url"
    wait_for 60 "$name funded" funded "$addr" "$url"
    start_member "$name" "${active[@]}"
    new_url=$(node_url "$name")
    wait_for 100 "$name synchronized" tracks_tip "$new_url" "$url" 2
    approve A "$addr" "$url" >"$LAB/logs/admission-$name.txt"
    register "$name" "$new_url" >"$LAB/logs/registration-$name.txt"
    active+=("$name")
    for n in "${active[@]}"; do
        wait_for 90 "membership on $n increased to ${#active[@]}" set_size_is "$(node_url "$n")" "${#active[@]}"
    done
done
observe() {
    local phase="$1" producers="$2" n first last
    shift 2
    first=$(( $(status_field "$url" height) + 2 ))
    last=$((first+7))
    local -a urls=()
    for n in "$@"; do
        urls+=("$(node_url "$n")")
        wait_for 130 "$phase: $n at height $last" height_at_least "$(node_url "$n")" "$last"
    done
    python3 "$REPO/scripts/validator-join/observe.py" --from "$first" --to "$last" --min-producers "$producers" --min-votes 3 --allow-qc-root-divergence --json-out "$LAB/logs/$phase.json" "${urls[@]}"
}
observe healthy 4 A B C D
if [[ ${SQC_SDK_SETTLEMENT:-0} == 1 ]]; then
    test -f "$REPO/sdk/sqc-sdk/dist/index.js"
    node "$REPO/scripts/validator-join/sdk-settlement.mjs" "$(node_url A)" "$(node_url B)" "$(node_url C)" "$(node_url D)" > "$LAB/logs/sdk-settlement.json"
    cat "$LAB/logs/sdk-settlement.json"
fi
node_stop D
observe maintenance 3 A B C
start_member D A B C
wait_for 120 'restarted D caught up' tracks_tip "$(node_url D)" "$url" 2
observe recovered 4 A B C D
# Retire the original signer. A fresh archive follower authenticates every block
# from genesis. A separate follower imports the exported state at a height the
# three surviving validators independently identify, then verifies new blocks.
unregister A "$url" >"$LAB/logs/retirement-A.txt"
for n in B C D; do
    wait_for 90 "A retired on $n" set_size_is "$(node_url "$n")" 3
done
node_stop A
url=$(node_url B)
observe rotated 3 B C D
members=(--peer "$(node_url B)" --peer "$(node_url C)" --peer "$(node_url D)")
TOKEN="" node_start F "$PORT_F" "${flags[@]}" "${members[@]}"
wait_for 120 'fresh archive follower replayed retired-signer chain' tracks_tip "$(node_url F)" "$url" 2
wait_for 60 'archive follower serves authenticated genesis' test_genesis_block "$(node_url F)" "$genesis"
wallet_new Receiver
recipient=$(wallet_addr Receiver)
fund "$recipient" 1 "$(node_url F)"
for n in B C D F; do
    wait_for 60 "transfer submitted through the independent follower confirmed on $n" funded "$recipient" "$(node_url "$n")"
done
node_stop F
checkpoint=$("$BIN/sqc-node" export-checkpoint "$LAB/data/F" "$LAB/published-checkpoint")
h=${checkpoint#height=}; h=${h%% *}
pin=$(hex32 "$url/block/$h" "d['hash']")
votes=${checkpoint#*votes_hash=}; votes=${votes%% *}
certificate_confirmed=false
for n in B C D; do
    [[ $(hex32 "$(node_url "$n")/block/$h" "d['hash']") == "$pin" ]]
    peer_votes=$(hex32 "$(node_url "$n")/block/$h" "__import__('base64').b64decode(d['header']['qc_root'], validate=True)")
    if [[ "$peer_votes" == "$votes" ]]; then certificate_confirmed=true; fi
done
[[ $certificate_confirmed == true ]]
[[ "$checkpoint" == *"block_hash=$pin "* ]]
node_start G "$PORT_G" "${flags[@]}" "${members[@]}" --state-checkpoint "$LAB/published-checkpoint" --checkpoint-block-hash "$pin" --checkpoint-votes-hash "$votes"
wait_for 120 'new checkpoint follower passed its authenticated anchor' height_at_least "$(node_url G)" "$((h+3))"
observe checkpoint-recovery 3 B C D G
echo 'PASS four-validator setup, membership rotation, archive replay, checkpoint import and quorum recovery'
