#!/usr/bin/env bash
set -euo pipefail

repo=$(cd "$(dirname "$0")/.." && pwd)
fixture=$(mktemp -d "$repo/.node-install-test.XXXXXX")
trap 'rm -rf -- "$fixture"' EXIT

export TEST_ROOT="$fixture"
export TEST_CHECKOUT="$fixture/checkout"
export TEST_COMMIT=1234567890abcdef1234567890abcdef12345678
export SQC_DATA_DIR="$fixture/var/sqc/data"
mkdir -p "$fixture/bin" "$fixture/etc/systemd/system" "$fixture/opt/sqc" \
  "$fixture/usr/local/bin" "$TEST_CHECKOUT/.git" "$SQC_DATA_DIR"
printf 'module test\n' > "$TEST_CHECKOUT/go.mod"

# Redirect stock install paths into the fixture. The entry points still
# render the real unit and run the normal update flow against these paths.
for script in install.sh sqc; do
  sed -e "s|/var/sqc|$fixture/var/sqc|g" \
    -e "s|/opt/sqc|$fixture/opt/sqc|g" \
    -e "s|/etc/systemd/system|$fixture/etc/systemd/system|g" \
    -e "s|/usr/local/bin/sqc|$fixture/usr/local/bin/sqc|g" \
    -e "s|/root/go|$fixture/go|g" \
    -e 's|^SQC_DIR=.*|SQC_DIR="$TEST_CHECKOUT"|' \
    "$repo/$script" > "$fixture/$script"
done

cat > "$fixture/bin/stub" <<'STUB'
#!/usr/bin/env bash
set -eu
name=${0##*/}
case "$name" in
  apt-get|ufw|sleep|id) ;;
  openssl)
    [ "${TEST_TOKEN_FAIL:-0}" = 0 ] || exit 1
    printf '%064d\n' 1
    ;;
  chown) printf '%s\n' "$*" >> "$TEST_ROOT/ownership" ;;
  install)
    printf 'install %s\n' "$*" >> "$TEST_ROOT/ownership"
    args=()
    while [ "$#" -gt 0 ]; do
      case $1 in
        -o|-g) shift 2 ;;
        *) args+=("$1"); shift ;;
      esac
    done
    exec /usr/bin/install "${args[@]}"
    ;;
  git)
    case ${1:-} in
      rev-parse) printf '%s\n' "$TEST_COMMIT" ;;
      log) printf '%s\n' "$TEST_COMMIT fixture" ;;
    esac
    ;;
  go)
    case ${1:-} in
      env) printf '%s\n' go1.26.12 ;;
      mod) ;;
      build)
        [ "${TEST_BUILD_FAIL:-0}" = 0 ] || exit 1
        stamp=""
        output=""
        while [ "$#" -gt 0 ]; do
          case $1 in
            -ldflags=*)
              if [[ $1 == *core/buildinfo.Commit=* ]]; then
                stamp=${1##*=}
              fi
              shift
              ;;
            -o) output=$2; shift 2 ;;
            *) shift ;;
          esac
        done
        printf '#!/bin/bash\n# commit %s\nprintf "%%s\\n" fixture-genesis-hash\n' "$stamp" > "$output"
        chmod 755 "$output"
        ;;
    esac
    ;;
  systemctl)
    printf '%s\n' "$*" >> "$TEST_ROOT/systemctl"
    case $1 in
      list-unit-files)
        if [ "${3:-}" = sqc-rpc.service ]; then
          printf '%s\n' 'sqc-rpc.service enabled'
        fi
        ;;
      show) printf '{ path=%s ; argv[]=%s%s ; }\n' "$TEST_EXEC" "$TEST_EXEC" "${TEST_EXEC_ARGS:+ $TEST_EXEC_ARGS}" ;;
      restart) grep -Fq "commit $TEST_COMMIT" "$TEST_EXEC" ;;
    esac
    ;;
  curl)
    if [[ "$*" == *'/genesis'* ]]; then
      while [ "$#" -gt 0 ] && [ "$1" != -o ]; do shift; done
      [ "$#" -ge 2 ]
      if [ "${TEST_GENESIS_DOWNLOAD:-ok}" = interrupted ]; then
        printf '{"validator_pubkey_hex":' > "$2"
        exit 18
      fi
      printf '%s\n' '{"validator_pubkey_hex":"010203"}' > "$2"
      exit 0
    fi
    case "${@: -1}" in
      */p2p/identity) printf '%s\n' '{"node_pubkey":"AQID"}' ;;
      */healthz)
        if [ -n "${TEST_HEALTH_URL:-}" ] && [ "${@: -1}" != "$TEST_HEALTH_URL" ]; then
          exit 7
        fi
        printf '{"status":"ok","commit":"%s"}\n' "${TEST_REPORTED_COMMIT:-$TEST_COMMIT}"
        ;;
      *) printf '%s\n' '{}' ;;
    esac
    ;;
esac
STUB
chmod +x "$fixture/bin/stub"
for name in apt-get ufw sleep id chown install git go systemctl curl openssl; do
  ln -s stub "$fixture/bin/$name"
done
export PATH="$fixture/bin:$PATH"

data_root="$fixture/var/sqc"
for path in "$data_root/validator.sqwallet" "$data_root/wallet.pass" \
  "$data_root/rpc-auth-token" "$SQC_DATA_DIR/vote-journal.json"; do
  printf 'fixture\n' > "$path"
  chmod 600 "$path"
  original=$(stat -c '%u:%g:%a' "$path")
  if bash "$fixture/install.sh" --rpc > "$fixture/output" 2>&1; then
    echo "RPC installer accepted a signer layout" >&2
    exit 1
  fi
  grep -Fq 'validator files found' "$fixture/output"
  [ "$(stat -c '%u:%g:%a' "$path")" = "$original" ]
  [ ! -e "$fixture/ownership" ]
  rm -- "$path"
done
echo "PASS: signer layouts are refused before changing ownership or modes"

if printf 'https://peer.invalid\n\n' |
  TEST_GENESIS_DOWNLOAD=interrupted bash "$fixture/install.sh" --rpc > "$fixture/output" 2>&1; then
  echo "RPC installer accepted an interrupted genesis download" >&2
  exit 1
fi
[ ! -e "$data_root/genesis.json" ] || {
  echo "RPC installer left a partial genesis at its final path" >&2
  exit 1
}
grep -Fq 'could not fetch genesis.json' "$fixture/output"
if compgen -G "$data_root/.genesis.*" > /dev/null; then
  echo "RPC installer left a temporary genesis file" >&2
  exit 1
fi
[ ! -e "$fixture/etc/systemd/system/sqc-rpc.service" ]
echo "PASS: an interrupted genesis download leaves no partial install"

printf '%s\n' '{"validator_pubkey_hex":"010203"}' > "$data_root/genesis.json"
cp "$data_root/genesis.json" "$fixture/original-genesis"
if printf 'https://peer.invalid\n{}\n' | bash "$fixture/install.sh" --rpc > "$fixture/output" 2>&1; then
  echo "RPC installer accepted a genesis with no validator key" >&2
  exit 1
fi
cmp "$data_root/genesis.json" "$fixture/original-genesis"
[ ! -e "$fixture/etc/systemd/system/sqc-rpc.service" ]
echo "PASS: a rejected genesis paste preserves the installed genesis"

rm -- "$data_root/genesis.json"
printf 'chain state\n' > "$SQC_DATA_DIR/preserved"
printf 'https://peer.invalid\n\n' | bash "$fixture/install.sh" --rpc > "$fixture/output" 2>&1
cmp "$data_root/genesis.json" "$fixture/original-genesis"
grep -Fxq "ReadWritePaths=$SQC_DATA_DIR" "$fixture/etc/systemd/system/sqc-rpc.service"
grep -Fxq "install -d -o root -g sqc -m 750 $data_root" "$fixture/ownership"
grep -Fxq -- "-hR sqc:sqc $SQC_DATA_DIR" "$fixture/ownership"
grep -Fq "root:sqc $data_root/.genesis." "$fixture/ownership"
[ "$(stat -c '%a' "$data_root/genesis.json")" = 640 ]
[ "$(cat "$SQC_DATA_DIR/preserved")" = "chain state" ]
echo "PASS: RPC install preserves data and limits service writes to the data directory"

for dest in "$fixture/opt/sqc/sqc-node" "$TEST_CHECKOUT/sqc-node"; do
  export TEST_EXEC="$dest"
  printf 'old binary\n' > "$dest"
  bash "$fixture/sqc" update > "$fixture/output" 2>&1
  grep -Fq "commit $TEST_COMMIT" "$dest"
  grep -Fq 'Update complete!' "$fixture/output"
  [ "$(cat "$SQC_DATA_DIR/preserved")" = "chain state" ]
done
echo "PASS: update replaces the binary for both installed and checkout layouts"

while IFS='|' read -r exec_args health_url; do
  if ! SQC_RPC= TEST_EXEC_ARGS="$exec_args" TEST_HEALTH_URL="$health_url" \
    bash "$fixture/sqc" update > "$fixture/output" 2>&1; then
    cat "$fixture/output" >&2
    exit 1
  fi
  grep -Fq 'Update complete!' "$fixture/output"
done <<'BINDINGS'
--data-dir /fixture/data --rpc-addr 127.0.0.1:18080 --log-level info|http://127.0.0.1:18080/healthz
--rpc-addr=0.0.0.0:18081|http://127.0.0.1:18081/healthz
--rpc-addr [::]:18082|http://[::1]:18082/healthz
--rpc-addr :18083|http://127.0.0.1:18083/healthz
--rpc-addr ${SQC_BIND_ADDR}|http://localhost:8080/healthz
BINDINGS
echo "PASS: update verifies the listener configured in the unit"

SQC_RPC=https://proxy.invalid:2443 TEST_EXEC_ARGS='--rpc-addr 127.0.0.1:18080' \
  TEST_HEALTH_URL=https://proxy.invalid:2443/healthz bash "$fixture/sqc" update > "$fixture/output" 2>&1
grep -Fq 'Update complete!' "$fixture/output"
echo "PASS: update honors an explicit RPC URL override"

if TEST_REPORTED_COMMIT=old bash "$fixture/sqc" update > "$fixture/output" 2>&1; then
  echo "Updater accepted a stale runtime commit" >&2
  exit 1
fi
grep -Fq 'did not report commit' "$fixture/output"
echo "PASS: update fails when the service reports an old commit"

printf 'existing binary\n' > "$TEST_EXEC"
true > "$fixture/systemctl"
if TEST_BUILD_FAIL=1 bash "$fixture/sqc" update > "$fixture/output" 2>&1; then
  echo "Updater accepted a failed build" >&2
  exit 1
fi
[ "$(cat "$TEST_EXEC")" = "existing binary" ]
if grep -Eq '^(stop|restart) ' "$fixture/systemctl"; then
  echo "Updater interrupted the service after a failed build" >&2
  exit 1
fi
echo "PASS: failed build preserves the running service and its binary"

if bash "$fixture/install.sh" --validator </dev/null > "$fixture/output" 2>&1; then
  echo "Validator installer accepted a missing password" >&2
  exit 1
fi
[ ! -e "$data_root/wallet.pass" ] || {
  echo "Validator installer saved a password file after the prompt failed" >&2
  exit 1
}
grep -Fq 'wallet password must be entered on a terminal' "$fixture/output"
[ ! -e "$data_root/validator.sqwallet" ]
echo "PASS: a failed validator password prompt leaves no credential files"

cat > "$data_root/genesis.json" <<'GENESIS'
{"chain_id":"fixture","validator_pubkey_hex":"010203","allocations":[{"address":"fixture"}],"total_supply":"26000000000"}
GENESIS
printf 'existing wallet\n' > "$data_root/validator.sqwallet"
printf '\r\n' > "$data_root/wallet.pass"
printf -v validator_install 'bash %q --validator' "$fixture/install.sh"
if printf 'fixture-pass\nfixture-pass\n' |
  TEST_TOKEN_FAIL=1 script -q -e -c "$validator_install" /dev/null > "$fixture/output" 2>&1; then
  echo "Validator installer accepted a failed token generator" >&2
  exit 1
fi
grep -Fq 'could not generate an RPC auth token' "$fixture/output"
[ "$(cat "$data_root/wallet.pass")" = fixture-pass ]
[ "$(stat -c '%a' "$data_root/wallet.pass")" = 600 ]
[ ! -e "$data_root/rpc-auth-token" ]
[ ! -e "$fixture/etc/systemd/system/sqc-validator.service" ]
echo "PASS: retry repairs a blank password file and a failed token generator leaves no token"

printf '\n' > "$data_root/rpc-auth-token"
bash "$fixture/install.sh" --validator </dev/null > "$fixture/output" 2>&1
[ "$(cat "$data_root/rpc-auth-token")" = "$(printf '%064d' 1)" ]
[ "$(stat -c '%a' "$data_root/rpc-auth-token")" = 600 ]
[ "$(cat "$data_root/wallet.pass")" = fixture-pass ]
[ "$(cat "$data_root/validator.sqwallet")" = "existing wallet" ]
grep -Fq -- "--rpc-auth-token-file $data_root/rpc-auth-token" "$fixture/etc/systemd/system/sqc-validator.service"
echo "PASS: retry repairs a blank token file and preserves existing wallet credentials"
