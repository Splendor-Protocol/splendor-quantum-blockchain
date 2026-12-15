#!/usr/bin/env bash
#
# run-authority-switch.sh: a sole validator A hands the chain to a new key B
# at checkpoint H, on real sqc-node processes, without a reset. Covers restarts
# at exactly H-1, H and H+1, refused bad amendments, A's real old-rules block
# H+1 refused by every amended node, full replay, a join from the H archive and
# a refused live snapshot above H. Builds sqc-node -tags authoritylab, the only
# build that reads SQC_AUTHORITY_LAB_FILE. Scratch chain, loopback ports, never
# a deployed network.
#
# Usage: scripts/validator-join/run-authority-switch.sh
# Env:   LAB, PORT_BASE, BLOCK_INTERVAL, H_TARGET, SHAPE (mainnet|hardened), KEEP,
#        VOTERS (1, or 4: replacement set B C D E, quorum 3, one voter offline)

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

VOTERS=${VOTERS:-1}
[[ "$VOTERS" == 1 || "$VOTERS" == 4 ]] || { echo "VOTERS must be 1 or 4" >&2; exit 1; }
PORT_BASE=$(pick_port_base "$PORT_BASE" 12) ||
	{ echo "no free run of 12 ports from $PORT_BASE" >&2; exit 1; }
port=$PORT_BASE
for name in A B F1 F2 X R J K P C D E; do
	printf -v "PORT_$name" '%d' "$port"
	printf -v "URL_$name" 'http://127.0.0.1:%d' "$port"
	port=$((port + 1))
done

CHAIN_ID=${CHAIN_ID:-splendor-quantum-authlab-$(date +%Y%m%d%H%M%S)}
TOKEN=$(head -c 24 /dev/urandom | xxd -p | tr -d '\n')
AMENDMENT=$LAB/amendment.json

trap 'code=$?; if [[ -z "${KEEP:-}" ]]; then lab_teardown; fi; exit $code' EXIT

# ── helpers ──────────────────────────────────────────────────────────────────

# amended NAME FLAGS...: node_start with the lab amendment in force and
# asserted (--authority-network lab).
amended() {
	local name="$1" port="PORT_$1"
	shift
	SQC_AUTHORITY_LAB_FILE="$AMENDMENT" node_start "$name" "${!port}" --authority-network lab "$@"
}

# replacement NAME: start NAME as a validator of the replacement set.
replacement() {
	amended "$1" --validator --wallet "$LAB/keys/$1.sqwallet" --wallet-pass-file "$LAB/run/wallet.pass" \
		--separate-node-key "${FOLLOW[@]}" "${VPEERS[@]}"
}

# node_pin NAME: the identity a running NAME presents to its peers.
node_pin() {
	local url="URL_$1"
	jget "${!url}/p2p/identity" "__import__('base64').b64decode(d['node_pubkey']).hex()"
}

# own_identity NAME: start NAME once without --validator so that it creates a
# node identity of its own, and record the pin for its peers (node_start).
own_identity() {
	rm -f "$LAB/data/$1/node_identity.key" # a copy of F2's
	amended "$1" "${FOLLOW[@]}"
	wait_for 30 "$1 has a node identity of its own" node_pin "$1" || die "$1 serves no identity"
	node_pin "$1" >"$LAB/run/$1.pin"
	[[ "$(cat "$LAB/run/$1.pin")" != "$(wallet_pubkey "$1")" ]] || die "$1's identity is its validator key"
	node_stop "$1"
}

# stop_now NAME: resume and terminate a frozen NAME: a TERM sent while a Go
# process is stopped can be lost. It is killed if it has not exited after 20 s.
stop_now() {
	local pid i
	pid=$(node_pid "$1")
	[[ -n "$pid" ]] || return 0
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

# stop_exactly HEIGHT NAME...: stop every NAME with its stored head at exactly
# HEIGHT. All of them are frozen (SIGSTOP) the moment the last one reports it,
# before any is stopped. Name every voter that is running.
stop_exactly() {
	local want="$1" name url ready got deadline=$((SECONDS + 120))
	shift
	while ((SECONDS < deadline)); do
		ready=1
		for name in "$@"; do
			url="URL_$name"
			height_at_least "${!url}" "$want" || { ready=0; break; }
		done
		if ((ready)); then
			for name in "$@"; do kill -STOP "$(node_pid "$name")" 2>/dev/null || true; done
			for name in "$@"; do stop_now "$name"; done
			for name in "$@"; do
				got=$(head_of "$name")
				((got == want)) || die "$name stopped at $got, not exactly at $want (busy machine? raise BLOCK_INTERVAL)"
			done
			return 0
		fi
		sleep 0.1
	done
	die "$* never all reached height $want"
}

# field TEXT NAME: the value of NAME=value in export-checkpoint's output line.
field() { printf '%s\n' "$1" | tr ' ' '\n' | sed -n "s/^$2=//p"; }

# head_of NAME: the stored head of a STOPPED node, read from its data dir.
head_of() {
	local out
	out=$("$BIN/sqc-node" export-checkpoint "$LAB/data/$1" "$LAB/tmp/head-$1-$RANDOM" 2>/dev/null) ||
		die "cannot read $1's stored head"
	field "$out" height
}

block_hash_at() { hex32 "$1/block/$2" "d['hash']"; }
producer() { jget "$1/block/$2" "'SQ:'+bytes(d['header']['validator_addr']).hex()"; }
voters() { jget "$1/block/$2" "','.join(sorted({'SQ:'+bytes(v['validator_addr']).hex() for v in d['votes']}))"; }
votes_from() { [[ ",$(voters "$URL_B" "$(status_field "$URL_B" height)")," == *",$1,"* ]]; }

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
say "chain id: $CHAIN_ID   ports: $PORT_BASE..$((PORT_BASE + 11))   H: $H_TARGET"

# The record's order is the leader order. Of four voters E starts last, so it
# gets the first round of H+2: that block waits for a round timeout, which is
# what lets the others be stopped at exactly H+1.
SET=(B)
if ((VOTERS == 4)); then
	i=$(((H_TARGET + 2) % 4)); SET=(B C D)
	SET=("${SET[@]:0:i}" E "${SET[@]:i}")
fi
wallet_new A
REPL=""; KEYS=""
for name in "${SET[@]}"; do
	wallet_new "$name"
	REPL="${REPL:+$REPL,}$(wallet_addr "$name")"
	KEYS="${KEYS:+$KEYS, }\"$(wallet_pubkey "$name")\""
done
QUORUM=$((VOTERS * 2 / 3 + 1))
ADDR_A=$(wallet_addr A); PK_A=$(wallet_pubkey A)
ADDR_B=$(wallet_addr B)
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

step "F1 and the producer stop at H-1; the producer restarts, seals H and stops there"
stop_exactly $((H_TARGET - 1)) A F1
node_start A "$PORT_A" --validator "${WALLET_A[@]}" "${GENESIS_FLAGS[@]}"
stop_exactly "$H_TARGET" A
CHECKPOINT_OUT=$("$BIN/sqc-node" export-checkpoint "$LAB/data/A" "$LAB/checkpoint-H") ||
	die "export-checkpoint on the stopped producer failed"
H=$(field "$CHECKPOINT_OUT" height); H_HASH=$(field "$CHECKPOINT_OUT" block_hash)
H_VOTES=$(field "$CHECKPOINT_OUT" votes_hash); H_ROOT=$(field "$CHECKPOINT_OUT" state_root)
[[ -n "$H" && -n "$H_HASH" && -n "$H_ROOT" ]] || die "unreadable checkpoint: $CHECKPOINT_OUT"
((H == H_TARGET)) || die "the checkpoint was exported at $H, not $H_TARGET"
ok "H=$H block=${H_HASH:0:16}… root=${H_ROOT:0:16}… (F1 stands at H-1)"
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
  "validators": [$KEYS]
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
	[[ "$(status_field "$u" head_qc_valid)" == True ]] || die "$u does not report a valid certificate for H"
done
ok "the chain is halted at H=$H on every node"
node_stop A; node_stop F2; node_stop B
for name in "${SET[@]}"; do [[ "$name" == B ]] || cp -R "$LAB/data/F2" "$LAB/data/$name"; done

# ── 3. a wrong or incomplete amendment refuses to start ──────────────────────

step "a node whose amendment does not match its database refuses to start"
cp -R "$LAB/data/F2" "$LAB/data/P"
write_amendment "$LAB/wrong.json" "$(printf '%s' "$H_HASH" | tr '0-9a-f' '1-9a-f0')" "$H_ROOT"
SQC_AUTHORITY_LAB_FILE="$LAB/wrong.json" refuses_to_start P "$PORT_P" "authority checkpoint not proven" \
	"${FOLLOW[@]}" || die "a mismatched checkpoint did not stop the node"
ok "mismatched checkpoint: refused"

# ── 4. upgrade and switch ────────────────────────────────────────────────────

step "B and F2 restart at H on the amendment; the $VOTERS-member replacement set seals H+1"
VPEERS=(--peer "$URL_F2" --peer "$URL_B")
((VOTERS == 4)) && VPEERS+=(--peer "$URL_C" --peer "$URL_D" --peer "$URL_E")
FIRST=(B); ((VOTERS == 4)) && FIRST=(B C D)
for name in "${SET[@]}"; do own_identity "$name"; done
amended F2 "${FOLLOW[@]}" --allow-plaintext-p2p --peer "$URL_B"
for name in "${FIRST[@]}"; do replacement "$name"; done
H1=$((H + 1))

# ── 5. restart at H+1 ────────────────────────────────────────────────────────

step "${FIRST[*]} and F2 stop with H+1 as their head, and restart there"
stop_exactly "$H1" "${FIRST[@]}" F2
ok "the replacement set sealed H+1=$H1; ${FIRST[*]} and F2 stopped there"
for name in "${FIRST[@]}"; do replacement "$name"; done
amended F2 "${FOLLOW[@]}" --allow-plaintext-p2p --peer "$URL_B"
wait_for 90 "the chain moved past $((H1 + 2)) after the restart" height_at_least "$URL_B" $((H1 + 2)) ||
	die "no blocks after restarting at H+1"
wait_for 60 "F2 follows B" tracks_tip "$URL_F2" "$URL_B" 2 || die "F2 lost the chain"
if ((VOTERS == 4)); then
	replacement E
	wait_for 90 "E votes" votes_from "$(wallet_addr E)" || die "E never voted"
	node_stop E
	h0=$(status_field "$URL_B" height)
	wait_for 90 "3 of 4 voters finalize with E offline" height_at_least "$URL_B" $((h0 + 4)) ||
		die "the set stalled with one voter offline"
	replacement E
	wait_for 90 "E is back and caught up" tracks_tip "$URL_E" "$URL_B" 2 || die "E did not catch up"
fi

# ── 6. F1 from below H, and A on its old key ─────────────────────────────────

step "F1 restarts below H, A restarts on its retired key; both follow B"
amended F1 "${FOLLOW[@]}" --peer "$URL_B" --peer "$URL_F2"
amended A --validator "${WALLET_A[@]}" "${GENESIS_FLAGS[@]}" --peer "$URL_B" --peer "$URL_F2"
for u in "$URL_F1" "$URL_A"; do
	wait_for 120 "$u follows B" tracks_tip "$u" "$URL_B" 2 || die "$u does not follow the replacement chain"
done
[[ "$(block_hash_at "$URL_F1" "$H")" == "$H_HASH" ]] || die "F1 applied another block at H"
ok "F1 applied the pinned block H on its way up"

# ── 7. the retired key on the old rules ──────────────────────────────────────

step "the retired key runs the old rules on its copy at H and pushes its own H+1"
# Isolated: a node whose peers are ahead holds its proposals, so X seals on
# its own, as a holder of the old key would; its real block is then posted.
node_start X "$PORT_X" --validator "${WALLET_A[@]}" "${GENESIS_FLAGS[@]}"
wait_for 60 "X sealed its own H+1 under the old rules" height_at_least "$URL_X" $((H1 + 1)) ||
	{ tail -20 "$LAB/logs/X.log" >&2; die "X did not produce"; }
X_H1=$(block_hash_at "$URL_X" "$H1")
B_H1=$(block_hash_at "$URL_B" "$H1")
[[ "$X_H1" != "$B_H1" ]] || die "X and B hold the same H+1"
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
amended R "${FOLLOW[@]}" --peer "$URL_B" --peer "$URL_F2"
wait_for 180 "R replayed to the tip" tracks_tip "$URL_R" "$URL_B" 2 || die "R did not replay"
[[ "$(block_hash_at "$URL_R" 1)" == "$(block_hash_at "$URL_B" 1)" ]] || die "R holds another block 1"

# ── 9. checkpoint join; live snapshot above H refused ────────────────────────

step "a fresh node joins from the checkpoint archive exported at H"
cp -R "$LAB/checkpoint-H" "$LAB/checkpoint-J"
amended J "${FOLLOW[@]}" --state-checkpoint "$LAB/checkpoint-J" \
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

# ── final invariants ─────────────────────────────────────────────────────

step "blocks agree on every amended node; the rule holds on both sides of H"
TIP=$(status_field "$URL_B" height)
NODES=("$URL_B" "$URL_F1" "$URL_F2" "$URL_A" "$URL_R")
((VOTERS == 4)) && NODES+=("$URL_C" "$URL_D" "$URL_E")
for u in "${NODES[@]}" "$URL_J"; do
	wait_for 60 "$u at $TIP" height_at_least "$u" "$TIP" || die "$u fell behind"
done
OBS=(--min-producers 2 --min-votes 1)
((VOTERS == 4)) && OBS+=(--allow-qc-root-divergence) # several valid certificates per block
python3 "$REPO/scripts/validator-join/observe.py" --from 1 --to "$TIP" "${OBS[@]}" \
	"${NODES[@]}" >/dev/null || die "nodes disagree on blocks 1..$TIP"
python3 "$REPO/scripts/validator-join/observe.py" --from "$H" --to "$TIP" "${OBS[@]}" \
	"$URL_J" "$URL_B" >/dev/null || die "the checkpoint joiner disagrees"
for u in "${NODES[@]}" "$URL_J"; do
	from=1
	[[ "$u" == "$URL_J" ]] && from=$H # J holds nothing below the checkpoint
	for ((h = from; h <= TIP; h++)); do
		if ((h <= H)); then
			[[ "$(producer "$u" "$h")" == "$ADDR_A" ]] || die "$u: block $h was not sealed by A"
		else
			[[ ",$REPL," == *",$(producer "$u" "$h"),"* ]] || die "$u: block $h was not sealed by the replacement set"
			IFS=, read -ra vs <<<"$(voters "$u" "$h")"
			((${#vs[@]} >= QUORUM)) || die "$u: block $h carries ${#vs[@]} votes, quorum is $QUORUM"
			for v in "${vs[@]}"; do [[ ",$REPL," == *",$v,"* ]] || die "$u: block $h has a vote from $v"; done
		fi
	done
	[[ "$(status_field "$u" validator_set_source)" == authority_amendment &&
		"$(status_field "$u" validator_set_size)" == "$VOTERS" ]] || die "$u: /status does not report the replacement set"
done
for n in "${SET[@]}"; do
	[[ "$(node_pin "$n")" == "$(cat "$LAB/run/$n.pin")" ]] || die "$n does not present the identity its peers pinned"
done
[[ "$(block_hash_at "$URL_B" "$H")" == "$H_HASH" ]] || die "block H is not the pin"
[[ "$(hex32 "$URL_B/block/$H1" "d['header']['prev_hash']")" == "$H_HASH" ]] || die "H+1 does not extend the pin"
ok "blocks 1..$TIP agree on every node: A up to H, the $VOTERS-member set with its quorum above"
for n in A B F1 F2 R J; do
	if grep -qE "panic|CRITICAL:" "$LAB/logs/$n.log"; then
		grep -nE "panic|CRITICAL:" "$LAB/logs/$n.log" | tail -3 >&2
		die "$n logged a panic or critical line"
	fi
done
printf '\n\033[1;32mPASS\033[0m: %s switched validator authority at H=%d (%s shape), tip %d\n' \
	"$CHAIN_ID" "$H" "$SHAPE" "$TIP" >&2
