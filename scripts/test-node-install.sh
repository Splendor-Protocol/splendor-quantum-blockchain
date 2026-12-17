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
      show) printf '{ path=%s ; argv[]=%s ; }\n' "$TEST_EXEC" "$TEST_EXEC" ;;
      restart) grep -Fq "commit $TEST_COMMIT" "$TEST_EXEC" ;;
    esac
    ;;
  curl)
    case "${@: -1}" in
      */p2p/identity) printf '%s\n' '{"node_pubkey":"AQID"}' ;;
      */healthz)
        printf '{"status":"ok","commit":"%s"}\n' "${TEST_REPORTED_COMMIT:-$TEST_COMMIT}"
        ;;
      *) printf '%s\n' '{}' ;;
    esac
    ;;
esac
STUB
chmod +x "$fixture/bin/stub"
for name in apt-get ufw sleep id chown install git go systemctl curl; do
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

printf '%s\n' '{"validator_pubkey_hex":"010203"}' > "$data_root/genesis.json"
printf 'chain state\n' > "$SQC_DATA_DIR/preserved"
printf 'https://peer.invalid\n\n' | bash "$fixture/install.sh" --rpc > "$fixture/output" 2>&1
grep -Fxq "ReadWritePaths=$SQC_DATA_DIR" "$fixture/etc/systemd/system/sqc-rpc.service"
grep -Fxq "install -d -o root -g sqc -m 750 $data_root" "$fixture/ownership"
grep -Fxq -- "-hR sqc:sqc $SQC_DATA_DIR" "$fixture/ownership"
grep -Fxq "root:sqc $data_root/genesis.json" "$fixture/ownership"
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
