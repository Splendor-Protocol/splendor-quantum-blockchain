#!/usr/bin/env bash
#
# run-authority-switch.sh: a sole-validator chain hands its validator
# authority to a replacement key at a pinned checkpoint H, on real sqc-node
# processes, without a reset and without touching block 0 or the genesis
# document.
#
# What it proves (each step exits non-zero with a diagnosis when it fails):
#
#   1. The genesis key A seals a history alone; followers F1, F2 and the
#      future replacement validator B (outside the set) follow it.
#   2. F1 stops below H. A stops; H is A's final head, read from its stopped
#      data directory with export-checkpoint (height, block hash, state root),
#      exactly as an operator would read the mainnet values. A copy of A's
#      data at H is kept for the retired-key probe below.
#   3. A node whose amendment pins a different block at H, or misses a value,
#      refuses to start.
#   4. Every node restarts on the amendment: B and F2 at H, F1 below H. B
#      seals H+1 alone, with a one-vote certificate, on the pinned parent.
#   5. B and F2 restart again at H+1; the chain continues.
#   6. A itself restarts on the amendment with its old key: it follows and
#      never seals again.
#   7. The retired key runs the OLD rules on its copy of the chain at H and
#      seals its own H+1. That real block, pushed over the sealed peer channel
#      and posted to POST /block, is refused by every amended node.
#   8. A fresh node replays the whole chain from genesis under the amendment.
#   9. A fresh node joins from the checkpoint archive exported at H and syncs
#      forward; it holds no block below H. A node asking a live peer for a
#      snapshot above H is refused, and so is an archive the retired key
#      sealed above H.
#  10. A follower that did NOT upgrade never accepts the replacement chain.
#  11. Blocks 1..tip agree on every amended node: retired key up to H, block
#      H is the pin, replacement key with a certificate above it.
#
# Only a binary built with -tags authoritylab reads the lab amendment file;
# a release binary refuses to start when SQC_AUTHORITY_LAB_FILE is set.
#
# Scratch chain id, loopback ports, a temporary directory. Never contacts a
# deployed network.
#
# Usage: scripts/validator-join/run-authority-switch.sh
# Env:   LAB, PORT_BASE, BLOCK_INTERVAL, H_TARGET, SHAPE (mainnet|hardened),
#        KEEP, LAB_LOG_LEVEL

set -euo pipefail

REPO=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
source "$REPO/scripts/validator-join/lib.sh"

LAB=${LAB:-/tmp/sqc-authority-lab}
BIN=$LAB/bin
PORT_BASE=${PORT_BASE:-23545}
BLOCK_INTERVAL=${BLOCK_INTERVAL:-2}
H_TARGET=${H_TARGET:-12}
SHAPE=${SHAPE:-mainnet}
WALLET_PASS=${WALLET_PASS:-labpass}
TREASURY=A

PORT_BASE=$(pick_port_base "$PORT_BASE" 11) ||
	{ echo "no free run of 11 ports from $PORT_BASE" >&2; exit 1; }
PORT_A=$PORT_BASE
PORT_B=$((PORT_BASE + 1))
PORT_F1=$((PORT_BASE + 2))
PORT_F2=$((PORT_BASE + 3))
PORT_X=$((PORT_BASE + 4))
PORT_R=$((PORT_BASE + 5))
PORT_J=$((PORT_BASE + 6))
PORT_K=$((PORT_BASE + 7))
PORT_U=$((PORT_BASE + 8))
PORT_P=$((PORT_BASE + 9))
url() { echo "http://127.0.0.1:$1"; }
URL_A=$(url "$PORT_A"); URL_B=$(url "$PORT_B"); URL_F1=$(url "$PORT_F1"); URL_F2=$(url "$PORT_F2")
URL_X=$(url "$PORT_X"); URL_R=$(url "$PORT_R"); URL_J=$(url "$PORT_J"); URL_U=$(url "$PORT_U")

CHAIN_ID=${CHAIN_ID:-splendor-quantum-authlab-$(date +%Y%m%d%H%M%S)}
TOKEN=$(head -c 24 /dev/urandom | xxd -p | tr -d '\n')
AMENDMENT=$LAB/amendment.json

trap 'code=$?; if [[ -z "${KEEP:-}" ]]; then lab_teardown; fi; exit $code' EXIT

# ── helpers ──────────────────────────────────────────────────────────────────

# amended NAME PORT FLAGS...: node_start with the lab amendment in force and
# asserted (--authority-network lab).
amended() {
	local name="$1" port="$2"
	shift 2
	SQC_AUTHORITY_LAB_FILE="$AMENDMENT" node_start "$name" "$port" --authority-network lab "$@"
}

# stop_now NAME: freeze NAME at once (SIGSTOP), so it cannot seal or apply
# anything more, then resume and terminate it: a TERM sent while a Go process
# is stopped can be lost. A node that has not exited after 20 s is killed;
# its stored head is what head_of reports either way.
stop_now() {
	local pid i
	pid=$(node_pid "$1")
	[[ -n "$pid" ]] || return 0
	kill -STOP "$pid" 2>/dev/null || true
	kill -CONT "$pid" 2>/dev/null || true
	kill -TERM "$pid" 2>/dev/null || true
	for ((i = 0; i < 200; i++)); do
		kill -0 "$pid" 2>/dev/null || break
		sleep 0.1
	done
	kill -KILL "$pid" 2>/dev/null || true
	wait "$pid" 2>/dev/null || true
	rm -f "$LAB/run/$1.pid"
}

# stop_at NAME URL HEIGHT: stop NAME the moment it reports HEIGHT or more.
stop_at() {
	local name="$1" u="$2" want="$3" h deadline=$((SECONDS + 120))
	while ((SECONDS < deadline)); do
		h=$(status_field "$u" height 2>/dev/null || echo 0)
		if ((h >= want)); then
			kill -STOP "$(node_pid "$name")" 2>/dev/null || true
			stop_now "$name"
			return 0
		fi
		sleep 0.1
	done
	die "$name never reached height $want"
}

# stop_all_at HEIGHT NAME URL [NAME URL...]: freeze every NAME the moment all
# of them report HEIGHT or more, then stop them.
stop_all_at() {
	local want="$1" i ok_all h deadline=$((SECONDS + 120))
	shift
	local -a names=() urls=()
	while (($# >= 2)); do names+=("$1"); urls+=("$2"); shift 2; done
	while ((SECONDS < deadline)); do
		ok_all=1
		for ((i = 0; i < ${#urls[@]}; i++)); do
			h=$(status_field "${urls[$i]}" height 2>/dev/null || echo 0)
			((h >= want)) || { ok_all=0; break; }
		done
		if ((ok_all)); then
			for ((i = 0; i < ${#names[@]}; i++)); do kill -STOP "$(node_pid "${names[$i]}")" 2>/dev/null || true; done
			for ((i = 0; i < ${#names[@]}; i++)); do stop_now "${names[$i]}"; done
			return 0
		fi
		sleep 0.1
	done
	die "${names[*]} never all reached height $want"
}

# head_of NAME: the stored head of a STOPPED node, read from its data dir.
head_of() {
	local out
	out=$("$BIN/sqc-node" export-checkpoint "$LAB/data/$1" "$LAB/tmp/head-$1-$RANDOM" 2>/dev/null) ||
		die "cannot read $1's stored head"
	printf '%s\n' "$out" | tr ' ' '\n' | sed -n 's/^height=//p'
}

block_hash_at() { hex32 "$1/block/$2" "d['hash']"; }

# refuses_to_start NAME PORT PATTERN FLAGS...: run a node in the foreground
# for up to 30 s; pass when it exits non-zero and its log matches PATTERN.
refuses_to_start() {
	local name="$1" port="$2" pattern="$3" log="$LAB/logs/$1.log" pid i
	shift 3
	mkdir -p "$LAB/data/$name"
	"$BIN/sqc-node" --data-dir "$LAB/data/$name" --rpc-addr "127.0.0.1:$port" \
		--metrics-addr "127.0.0.1:$((port + 1000))" --chain-id "$CHAIN_ID" \
		--allow-private-peers --log-level info "$@" >"$log" 2>&1 &
	pid=$!
	for ((i = 0; i < 300; i++)); do
		kill -0 "$pid" 2>/dev/null || break
		sleep 0.1
	done
	if kill -0 "$pid" 2>/dev/null; then
		kill "$pid" 2>/dev/null || true
		wait "$pid" 2>/dev/null || true
		bad "$name kept running"
		tail -5 "$log" >&2
		return 1
	fi
	# A start-up refusal exits non-zero. A node whose state sync fails for
	# good logs the error and shuts down cleanly (exit 0); callers that test
	# that path set ALLOW_CLEAN_EXIT=1.
	if wait "$pid" && [[ -z "${ALLOW_CLEAN_EXIT:-}" ]]; then
		bad "$name exited 0"
		return 1
	fi
	grep -qE "$pattern" "$log" || { bad "$name exited without /$pattern/:"; tail -5 "$log" >&2; return 1; }
}

# ── build and genesis ────────────────────────────────────────────────────────

step "build the lab binaries and a $SHAPE-shaped scratch chain"
# Only ever delete a directory this lab created.
if [[ -e "$LAB" && ! -f "$LAB/.sqc-authority-lab" ]]; then
	die "$LAB exists and was not created by this lab; pick another LAB"
fi
rm -rf "$LAB"
mkdir -p "$LAB"/{bin,data,logs,run,keys,tmp}
touch "$LAB/.sqc-authority-lab"
printf '%s' "$WALLET_PASS" >"$LAB/run/wallet.pass"
chmod 600 "$LAB/run/wallet.pass"
(cd "$REPO" && go build -tags authoritylab -o "$BIN/sqc-node" ./cmd/node) || die "build sqc-node"
(cd "$REPO" && go build -o "$BIN/sqc-wallet" ./cmd/wallet) || die "build sqc-wallet"
(cd "$REPO" && go build -o "$BIN/sqc-modcall" ./cmd/sqc-modcall) || die "build sqc-modcall"
say "chain id: $CHAIN_ID   ports: $PORT_BASE..$((PORT_BASE + 9))   target H about $H_TARGET"

for name in A B; do wallet_new "$name"; done
ADDR_A=$(wallet_addr A); PK_A=$(wallet_pubkey A)
ADDR_B=$(wallet_addr B); PK_B=$(wallet_pubkey B)
ok "A (genesis key, to be retired) = $ADDR_A"
ok "B (replacement key)            = $ADDR_B"

FORKS='"module_revert_v1": 1, "modules_v2": 1, "multi_validator": 1, "qrc1155_v1": 1, "qrc20_v2": 1, "validators_admission_v1": 1, "validators_v1": 1'
case "$SHAPE" in
mainnet) ;;
hardened) FORKS="$FORKS"', "bft_rounds_v1": 1, "validators_hardening_v1": 1, "qc_round_v1": 1' ;;
*) die "SHAPE must be mainnet or hardened" ;;
esac
cat >"$LAB/genesis.json" <<EOF
{
  "chain_id": "$CHAIN_ID",
  "network_name": "Splendor Quantum Chain authority switch lab",
  "timestamp": 1741545600,
  "validator_pubkey_hex": "$PK_A",
  "allocations": [
    { "address": "$ADDR_A", "balance": "26000000000000000000000000000", "comment": "lab treasury and genesis validator" }
  ],
  "total_supply": "26000000000000000000000000000",
  "forks": { $FORKS }
}
EOF
DOC_HASH=$("$BIN/sqc-node" genesis-hash "$LAB/genesis.json")
GENESIS_FLAGS=(--genesis "$LAB/genesis.json" --genesis-doc-hash "$DOC_HASH")
WALLET_A=(--wallet "$LAB/keys/A.sqwallet" --wallet-pass-file "$LAB/run/wallet.pass")
WALLET_B=(--wallet "$LAB/keys/B.sqwallet" --wallet-pass-file "$LAB/run/wallet.pass")

# ── 1. historical chain ──────────────────────────────────────────────────────

step "the genesis key seals alone; F1, F2 and B (outside the set) follow"
node_start A "$PORT_A" --validator "${WALLET_A[@]}" "${GENESIS_FLAGS[@]}"
wait_for 60 "A serving on $CHAIN_ID" serving "$URL_A" || die "A never came up"
wait_for 60 "A sealed block 2" height_at_least "$URL_A" 2 || die "A is not producing"
GENESIS_HASH=$(block_hash_at "$URL_A" 0) || die "cannot read block 0"
FOLLOW=("${GENESIS_FLAGS[@]}" --genesis-hash "$GENESIS_HASH" --validator-pubkey-hex "$PK_A")
node_start F1 "$PORT_F1" "${FOLLOW[@]}" --peer "$URL_A"
node_start F2 "$PORT_F2" "${FOLLOW[@]}" --peer "$URL_A"
node_start B "$PORT_B" --validator "${WALLET_B[@]}" "${FOLLOW[@]}" --peer "$URL_A"
fund "$ADDR_B" 10 "$URL_A" || die "transfer to B failed"
wait_for 60 "a transfer landed (B holds SPLD)" funded "$ADDR_B" "$URL_A"
for u in "$URL_F1" "$URL_F2" "$URL_B"; do
	wait_for 90 "$u follows A" tracks_tip "$u" "$URL_A" 2 || die "$u does not follow"
done

# ── 2. stop below H, stop at H, read the checkpoint ──────────────────────────

step "F1 stops below the checkpoint, then the producer stops: its head is H"
stop_at F1 "$URL_F1" $((H_TARGET - 1))
F1_STOP=$(head_of F1)
stop_at A "$URL_A" $((F1_STOP + 1))
CHECKPOINT_OUT=$("$BIN/sqc-node" export-checkpoint "$LAB/data/A" "$LAB/checkpoint-H") ||
	die "export-checkpoint on the stopped producer failed"
H=$(printf '%s\n' "$CHECKPOINT_OUT" | tr ' ' '\n' | sed -n 's/^height=//p')
H_HASH=$(printf '%s\n' "$CHECKPOINT_OUT" | tr ' ' '\n' | sed -n 's/^block_hash=//p')
H_VOTES=$(printf '%s\n' "$CHECKPOINT_OUT" | tr ' ' '\n' | sed -n 's/^votes_hash=//p')
H_ROOT=$(printf '%s\n' "$CHECKPOINT_OUT" | tr ' ' '\n' | sed -n 's/^state_root=//p')
[[ -n "$H" && -n "$H_HASH" && -n "$H_ROOT" ]] || die "unreadable checkpoint: $CHECKPOINT_OUT"
((F1_STOP < H)) || die "F1 stopped at $F1_STOP, not below H=$H"
ok "H=$H block=${H_HASH:0:16}… root=${H_ROOT:0:16}… (F1 stopped at $F1_STOP = H-$((H - F1_STOP)))"
cp -R "$LAB/data/A" "$LAB/data/X"
ok "kept a copy of A's data at H for the retired-key probe"

write_amendment() {
	local file="$1" hash="$2" root="$3"
	cat >"$file" <<EOF
{
  "network": "lab",
  "chain_id": "$CHAIN_ID",
  "genesis_hash": "$GENESIS_HASH",
  "genesis_validator": "$ADDR_A",
  "height": $H,
  "block_hash": "$hash",
  "state_root": "$root",
  "votes_hash": "$H_VOTES",
  "validators": ["$PK_B"]
}
EOF
}
write_amendment "$AMENDMENT" "$H_HASH" "$H_ROOT"

step "A serves its history with --vote-only, so F2 and B reach H and nobody seals H+1"
node_start A "$PORT_A" --validator --vote-only "${WALLET_A[@]}" "${GENESIS_FLAGS[@]}"
for u in "$URL_F2" "$URL_B"; do
	wait_for 60 "$u reached H=$H" height_at_least "$u" "$H" || die "$u never reached H"
done
sleep $((BLOCK_INTERVAL * 3))
[[ "$(status_field "$URL_A" height)" == "$H" ]] || die "a block was sealed above H before the switch"
for u in "$URL_F2" "$URL_B"; do
	[[ "$(block_hash_at "$u" "$H")" == "$H_HASH" ]] || die "$u holds another block at H"
done
ok "the chain is halted at H=$H on every node"
node_stop A; node_stop F2; node_stop B

# ── 3. a wrong or incomplete amendment refuses to start ──────────────────────

step "a node whose amendment does not match its database refuses to start"
cp -R "$LAB/data/F2" "$LAB/data/P"
write_amendment "$LAB/wrong.json" "$(printf '%s' "$H_HASH" | tr '0-9a-f' '1-9a-f0')" "$H_ROOT"
SQC_AUTHORITY_LAB_FILE="$LAB/wrong.json" refuses_to_start P "$PORT_P" "authority checkpoint not proven" \
	"${FOLLOW[@]}" || die "a mismatched checkpoint did not stop the node"
ok "mismatched checkpoint: refused"
write_amendment "$LAB/incomplete.json" "$H_HASH" ""
SQC_AUTHORITY_LAB_FILE="$LAB/incomplete.json" refuses_to_start P "$PORT_P" "incomplete" \
	"${FOLLOW[@]}" || die "an incomplete amendment did not stop the node"
ok "incomplete amendment: refused"
refuses_to_start P "$PORT_P" "authority-network" --authority-network lab "${FOLLOW[@]}" ||
	die "--authority-network passed on a binary run without the amendment"
ok "--authority-network without the amendment: refused"

# ── 4. upgrade and switch ────────────────────────────────────────────────────

step "B and F2 restart at H on the amendment; B seals H+1 alone"
amended F2 "$PORT_F2" "${FOLLOW[@]}" --allow-plaintext-p2p --peer "$URL_B"
amended B "$PORT_B" --validator "${WALLET_B[@]}" "${FOLLOW[@]}" --peer "$URL_F2"
H1=$((H + 1))

# ── 5. restart at H+1 ────────────────────────────────────────────────────────

step "B and F2 stop the moment both hold H+1, and restart there"
stop_all_at "$H1" B "$URL_B" F2 "$URL_F2"
B_STOP=$(head_of B); F2_STOP=$(head_of F2)
((B_STOP == H1 && F2_STOP == H1)) || die "B stopped at $B_STOP, F2 at $F2_STOP, not both at H+1=$H1"
ok "B sealed H+1=$H1 alone; B stopped at $B_STOP, F2 at $F2_STOP"
amended B "$PORT_B" --validator "${WALLET_B[@]}" "${FOLLOW[@]}" --peer "$URL_F2"
amended F2 "$PORT_F2" "${FOLLOW[@]}" --allow-plaintext-p2p --peer "$URL_B"
wait_for 90 "the chain moved past $((B_STOP + 2)) after the restart" height_at_least "$URL_B" $((B_STOP + 2)) ||
	die "no blocks after restarting at H+1"
wait_for 60 "F2 follows B" tracks_tip "$URL_F2" "$URL_B" 2 || die "F2 lost the chain"

# ── 6. F1 from below H, and A on its old key ─────────────────────────────────

step "F1 restarts below H, A restarts on its retired key; both follow B"
amended F1 "$PORT_F1" "${FOLLOW[@]}" --peer "$URL_B" --peer "$URL_F2"
amended A "$PORT_A" --validator "${WALLET_A[@]}" "${GENESIS_FLAGS[@]}" --peer "$URL_B" --peer "$URL_F2"
for u in "$URL_F1" "$URL_A"; do
	wait_for 120 "$u follows B" tracks_tip "$u" "$URL_B" 2 || die "$u does not follow the replacement chain"
done
[[ "$(block_hash_at "$URL_F1" "$H")" == "$H_HASH" ]] || die "F1 applied another block at H"
ok "F1 applied the pinned block H on its way up"

# ── 7. the retired key on the old rules ──────────────────────────────────────

step "the retired key runs the old rules on its copy at H and pushes its own H+1"
# Isolated: a node whose peers are ahead holds its proposals (not synced), so
# X seals on its own, the way a holder of the old key would, and its real
# block is then pushed at every amended node.
node_start X "$PORT_X" --validator "${WALLET_A[@]}" "${GENESIS_FLAGS[@]}"
wait_for 60 "X sealed its own H+1 under the old rules" height_at_least "$URL_X" $((H1 + 1)) ||
	{ tail -20 "$LAB/logs/X.log" >&2; die "X did not produce"; }
X_H1=$(block_hash_at "$URL_X" "$H1")
B_H1=$(block_hash_at "$URL_B" "$H1")
[[ "$X_H1" != "$B_H1" ]] || die "X and B hold the same H+1"
for target in "$URL_B" "$URL_F1" "$URL_F2" "$URL_A"; do
	out=$("$BIN/sqc-modcall" push --from "$URL_X" --height "$H1" --target "$target" --auth-token "$TOKEN" 2>&1) ||
		{ printf '%s\n' "$out" >&2; die "$target ACCEPTED the retired key's block H+1, or the probe failed"; }
	printf '%s' "$out" | grep -q "not in the replacement validator set" ||
		{ printf '%s\n' "$out" >&2; die "$target refused X's block for another reason"; }
done
ok "sealed push of X's H+1 refused by B, F1, F2 and A: not in the replacement validator set"
curl -fsS "$URL_X/block/$H1" >"$LAB/tmp/x-h1.json" || die "cannot read X's H+1"
code=$(curl -s -o "$LAB/tmp/probe.out" -w '%{http_code}' -X POST "$URL_F2/block" \
	-H 'Content-Type: application/json' -H "X-Node-Auth: $TOKEN" --data-binary "@$LAB/tmp/x-h1.json")
[[ "$code" != "200" ]] || die "F2 ACCEPTED the retired key's block H+1 on POST /block"
grep -q "not in the replacement validator set" "$LAB/tmp/probe.out" ||
	{ cat "$LAB/tmp/probe.out" >&2; die "F2 refused X's block for the wrong reason"; }
ok "plaintext POST /block of X's H+1 to F2: HTTP $code"
for u in "$URL_B" "$URL_F1" "$URL_F2" "$URL_A"; do
	[[ "$(block_hash_at "$u" "$H1")" == "$B_H1" ]] || die "$u holds the retired key's H+1"
done
ok "every amended node kept B's H+1"

# ── 8. full replay ───────────────────────────────────────────────────────────

step "a fresh node replays the whole chain from genesis under the amendment"
amended R "$PORT_R" "${FOLLOW[@]}" --peer "$URL_B" --peer "$URL_F2"
wait_for 180 "R replayed to the tip" tracks_tip "$URL_R" "$URL_B" 2 || die "R did not replay"
[[ "$(block_hash_at "$URL_R" 1)" == "$(block_hash_at "$URL_B" 1)" ]] || die "R holds another block 1"

# ── 9. checkpoint join; live snapshot above H refused ────────────────────────

step "a fresh node joins from the checkpoint archive exported at H"
cp -R "$LAB/checkpoint-H" "$LAB/checkpoint-J"
amended J "$PORT_J" "${FOLLOW[@]}" --state-checkpoint "$LAB/checkpoint-J" \
	--checkpoint-block-hash "$H_HASH" --checkpoint-votes-hash "$H_VOTES" --peer "$URL_B" --peer "$URL_F2"
wait_for 120 "J imported H and reached the tip" tracks_tip "$URL_J" "$URL_B" 2 ||
	{ tail -30 "$LAB/logs/J.log" >&2; die "J did not join from the checkpoint"; }
if curl -fsS "$URL_J/block/1" >/dev/null 2>&1; then die "J holds block 1: it replayed instead of importing"; fi
[[ "$(block_hash_at "$URL_J" "$H")" == "$H_HASH" ]] || die "J's checkpoint block is not the pin"
ok "J holds no block below H and follows the replacement chain"

step "a live snapshot above H is refused"
ALLOW_CLEAN_EXIT=1 SQC_AUTHORITY_LAB_FILE="$AMENDMENT" refuses_to_start K "$PORT_K" "not the pinned authority checkpoint" \
	--authority-network lab "${FOLLOW[@]}" --state-sync --peer "$URL_B" ||
	die "a live state sync above H was not refused"
ok "live state sync above H: refused"

# ── 10. a follower that did not upgrade ──────────────────────────────────────

step "a follower that did not upgrade never accepts the replacement chain"
node_start U "$PORT_U" "${FOLLOW[@]}" --peer "$URL_B" --peer "$URL_F2"
wait_for 120 "U replayed up to H" height_at_least "$URL_U" "$H" || die "U did not reach H"
sleep $((BLOCK_INTERVAL * 5))
U_H1=$(block_hash_at "$URL_U" "$H1" 2>/dev/null || true)
[[ "$U_H1" != "$B_H1" ]] || die "an un-upgraded node applied the replacement block"
if [[ -n "$U_H1" ]]; then
	ok "U is on the retired key's fork above H (it must upgrade before H)"
else
	ok "U stopped at H=$(status_field "$URL_U" height)"
fi
node_stop U

step "an archive the retired key sealed above H is refused"
node_stop X
X_OUT=$("$BIN/sqc-node" export-checkpoint "$LAB/data/X" "$LAB/checkpoint-X") || die "export X"
X_HASH=$(printf '%s\n' "$X_OUT" | tr ' ' '\n' | sed -n 's/^block_hash=//p')
X_VOTES=$(printf '%s\n' "$X_OUT" | tr ' ' '\n' | sed -n 's/^votes_hash=//p')
ALLOW_CLEAN_EXIT=1 SQC_AUTHORITY_LAB_FILE="$AMENDMENT" refuses_to_start K2 "$PORT_K" "not the pinned authority checkpoint" \
	--authority-network lab "${FOLLOW[@]}" --state-checkpoint "$LAB/checkpoint-X" \
	--checkpoint-block-hash "$X_HASH" --checkpoint-votes-hash "$X_VOTES" ||
	die "the retired key's archive above H was not refused"
ok "retired-key archive at $(printf '%s\n' "$X_OUT" | tr ' ' '\n' | sed -n 's/^height=//p'): refused"

# ── 11. final invariants ─────────────────────────────────────────────────────

step "blocks agree on every amended node; the rule holds on both sides of H"
TIP=$(status_field "$URL_B" height)
for u in "$URL_F1" "$URL_F2" "$URL_A" "$URL_R" "$URL_J"; do
	wait_for 60 "$u at $TIP" height_at_least "$u" "$TIP" || die "$u fell behind"
done
OBS=(--checkpoint "$H" --block-hash "$H_HASH" --retired "$ADDR_A" --replacement "$ADDR_B")
python3 "$REPO/scripts/validator-join/authority-observe.py" "${OBS[@]}" --from 1 --to "$TIP" \
	"$URL_B" "$URL_F1" "$URL_F2" "$URL_A" "$URL_R" || die "the chain does not show the switch"
python3 "$REPO/scripts/validator-join/authority-observe.py" "${OBS[@]}" --from "$H" --to "$TIP" \
	"$URL_J" "$URL_B" >/dev/null || die "the checkpoint joiner disagrees"
for n in A B F1 F2 R J; do
	if grep -qE "panic|CRITICAL:" "$LAB/logs/$n.log"; then
		grep -nE "panic|CRITICAL:" "$LAB/logs/$n.log" | tail -3 >&2
		die "$n logged a panic or critical line"
	fi
done
st=$(curl -fsS "$URL_B/status")
printf '%s' "$st" | python3 -c '
import json,sys
d=json.load(sys.stdin)
assert d.get("authority_amendment")=="lab", d
assert d.get("head_qc_valid") is True, d
print("  /status: authority_amendment=%s authority_height=%s authority_set_size=%s head_qc_valid=%s" %
      (d["authority_amendment"], d["authority_height"], d["authority_set_size"], d["head_qc_valid"]))' ||
	die "/status does not report the amendment"

printf '\n\033[1;32mPASS\033[0m: %s switched validator authority at H=%d (%s shape), tip %d\n' \
	"$CHAIN_ID" "$H" "$SHAPE" "$TIP" >&2
