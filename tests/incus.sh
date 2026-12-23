#!/usr/bin/env bash
# @@License : WTFPL
set -eo pipefail

project_dir=$(git rev-parse --show-toplevel 2>/dev/null) || {
  echo 'ERROR: tests/incus.sh must run inside the repository' >&2
  exit 2
}
cd "$project_dir"

project_name=$(sed -n 's/^project_name:[[:space:]]*//p' "$project_dir/IDEA.md" 2>/dev/null | head -n1 | tr -d '[:space:]')
project_org=$(sed -n 's/^project_org:[[:space:]]*//p' "$project_dir/IDEA.md" 2>/dev/null | head -n1 | tr -d '[:space:]')
project_name=${project_name:-$(basename "$project_dir")}
project_org=${project_org:-$(git remote get-url origin 2>/dev/null | sed -E 's|.*/([^/]+)/[^/]+(\.git)?$|\1|')}
project_org=${project_org:-$(basename "$(dirname "$project_dir")")}
commit_id=$(git -C "$project_dir" rev-parse --short=7 HEAD)
internal_name=${INTERNAL_NAME:-$(sed -n 's/^internal_name:[[:space:]]*//p' "$project_dir/IDEA.md" 2>/dev/null | head -n1 | tr -d '[:space:]')}
internal_name=${internal_name:-$project_name}
internal_org=${INTERNAL_ORG:-$project_org}
mode=${1:-all}
case "$mode" in
  systemd | openrc) modes=$mode ;;
  all) modes='systemd openrc' ;;
  *)
    echo "Usage: $0 [systemd|openrc|all]" >&2
    exit 2
    ;;
esac

for tool in incus timeout docker; do
  if ! command -v "$tool" >/dev/null 2>&1; then
    echo "ERROR: $tool is required by tests/incus.sh" >&2
    exit 69
  fi
done
if ! timeout 15 incus info >/dev/null 2>&1; then
  echo 'ERROR: Incus is unavailable or not initialized' >&2
  exit 69
fi

project_tmp_dir=${TMPDIR:-$HOME/.local/tmp}/$project_org/$internal_name
mkdir -p "$project_tmp_dir/runs" "$project_tmp_dir/go/mod" "$project_tmp_dir/go/build"
task_dir=$(mktemp -d "$project_tmp_dir/runs/${internal_name}-XXXXXX")
chmod 0700 "$task_dir"
bin_dir=${BINDIR:-$task_dir/binaries}
case "$bin_dir" in /*) ;; *) bin_dir="$project_dir/$bin_dir" ;; esac
mkdir -p "$bin_dir"
go_cache=${GO_CACHE:-$project_tmp_dir/go/mod}
go_build=${GO_BUILD:-$project_tmp_dir/go/build}
mkdir -p "$go_cache" "$go_build/xdg" "$go_build/tmp"

suffix=$(od -An -N4 -tx1 /dev/urandom | tr -d ' \n')
container_prefix="${project_name}-${suffix}"
containers=()
incus_op_timeout=${INCUS_OP_TIMEOUT:-60}
incus_install_timeout=${INCUS_INSTALL_TIMEOUT:-900}
incus_run_timeout=${INCUS_RUN_TIMEOUT:-3600}
incus_cpus=${INCUS_CPUS:-2}
incus_mem=${INCUS_MEM:-4GiB}
incus_cpu_priority=${INCUS_CPU_PRIORITY:-2}

cleanup() {
  local container
  for container in "${containers[@]}"; do
    timeout "$incus_op_timeout" incus delete --force "$container" >/dev/null 2>&1 || true
  done
  rm -r -- "$task_dir"
  if timeout 30 incus list "^${container_prefix}-" --format csv -c n 2>/dev/null | grep -q .; then
    echo "ERROR: Incus instances remain with prefix ${container_prefix}-" >&2
    return 1
  fi
}
trap cleanup EXIT INT TERM

echo "Building $project_name local-platform binaries with the Docker Go toolchain..."
version=${VERSION:-$(cat "$project_dir/release.txt" 2>/dev/null || true)}
version=${version:-$commit_id}
build_epoch=$(date -u +%s)
official_site=${OFFICIAL_SITE:-}
if [ -z "$official_site" ] && [ -r "$project_dir/site.txt" ]; then
  official_site=$(cat "$project_dir/site.txt")
fi
build_ldflags="-X 'main.Version=$version' -X 'main.CommitID=$commit_id' -X 'main.BuildEpoch=$build_epoch' -X 'main.OfficialSite=$official_site'"
docker run --rm --no-healthcheck --name "${project_name}-${suffix}" \
  -v "$project_dir:/app" -v "$bin_dir:/buildout" \
  -v "$go_cache:/usr/local/share/go/pkg/mod" -v "$go_build:/usr/local/share/go/cache" \
  -w /app -e CGO_ENABLED=0 -e GOFLAGS=-buildvcs=false \
  -e GOMODCACHE=/usr/local/share/go/pkg/mod -e GOCACHE=/usr/local/share/go/cache \
  -e XDG_CACHE_HOME=/usr/local/share/go/cache/xdg -e GOTMPDIR=/usr/local/share/go/cache/tmp \
  -e BUILD_GCFLAGS='all=-N -l' -e BUILD_LDFLAGS="$build_ldflags" \
  -e PROJECT_NAME="$project_name" \
  casjaysdev/go:latest sh -c 'set -e; go mod download; GOOS=$(go env GOOS) GOARCH=$(go env GOARCH) go build -buildvcs=false -gcflags "$BUILD_GCFLAGS" -ldflags "$BUILD_LDFLAGS" -o "/buildout/$PROJECT_NAME" ./src; if [ -d src/client ]; then GOOS=$(go env GOOS) GOARCH=$(go env GOARCH) go build -buildvcs=false -gcflags "$BUILD_GCFLAGS" -ldflags "$BUILD_LDFLAGS" -o "/buildout/$PROJECT_NAME-cli" ./src/client; fi'
if [ ! -x "$bin_dir/$project_name" ]; then
  echo "ERROR: expected executable $bin_dir/$project_name" >&2
  exit 1
fi

iexec() {
  local seconds=$1 container=$2
  shift 2
  timeout "$seconds" incus exec "$container" -- "$@"
}

remote_lib=$(
  cat <<'REMOTE_LIB'
set -eo pipefail
failures=0
fail() { printf 'FAIL: %s\n' "$*" >&2; failures=$((failures + 1)); }
check() { local label=$1; shift; if "$@" >/dev/null 2>&1; then printf 'PASS: %s\n' "$label"; else fail "$label"; fi; }
check_not() { local label=$1; shift; if "$@" >/dev/null 2>&1; then fail "$label"; else printf 'PASS: %s\n' "$label"; fi; }
wait_for() { local limit=$1; shift; local i; for ((i=0; i<limit; i++)); do "$@" >/dev/null 2>&1 && return 0; sleep 1; done; return 1; }
config_file="/etc/${INTERNAL_ORG}/${INTERNAL_NAME}/server.yml"
port() { awk '/^server:/ {s=1; next} /^[^[:space:]#]/ {s=0} s && /^[[:space:]]+port:/ {v=$2; gsub(/[^0-9,]/, "", v); sub(/,.*/, "", v); print v; exit}' "$config_file"; }
health_url() { printf 'http://127.0.0.1:%s/api/v1/server/healthz' "$(port)"; }
health() { curl -q -LSsf --max-time 10 -H 'Accept: application/json' "$(health_url)"; }
health_up() { health | jq -e '.status' >/dev/null; }
overlay() { health | jq -r ".features.$1.$2"; }
if [ "$INIT_MODE" = systemd ]; then
  unit_file="/etc/systemd/system/${INTERNAL_NAME}.service"
  svc_active() { systemctl is-active --quiet "$INTERNAL_NAME"; }
  svc_enabled() { systemctl is-enabled --quiet "$INTERNAL_NAME"; }
  svc_pid() { systemctl show -p MainPID --value "$INTERNAL_NAME"; }
else
  unit_file="/etc/init.d/${INTERNAL_NAME}"
  svc_active() { rc-service "$INTERNAL_NAME" status 2>&1 | grep -q started; }
  svc_enabled() { rc-update show default | grep -qw "$INTERNAL_NAME"; }
  svc_pid() { cat "/var/run/${INTERNAL_ORG}/${INTERNAL_NAME}/${INTERNAL_NAME}.pid"; }
fi
svc_stopped() { ! svc_active; }
i2p_enabled() { [ "$(overlay i2p enabled)" = true ]; }
i2p_disabled() { [ "$(overlay i2p enabled)" = false ]; }
REMOTE_LIB
)

remote_main=$(
  cat <<'REMOTE_MAIN'
echo "=== $INIT_MODE identity ==="
if [ "$INIT_MODE" = systemd ]; then
  check 'systemd is PID 1' test "$(cat /proc/1/comm)" = systemd
  check_not 'OpenRC is not active' test -d /run/openrc
else
  check 'OpenRC is active' test -d /run/openrc
  check_not 'systemd is not active' test -d /run/systemd/system
fi

echo '=== service install/start ==='
"$PROJECT_NAME" --service --install
check 'service unit exists' test -f "$unit_file"
check 'service enabled' svc_enabled
check 'service becomes active' wait_for 60 svc_active
check 'health responds' wait_for 90 health_up
check 'service account exists' getent passwd "$INTERNAL_NAME"
check 'service process runs as its dedicated account' test "$(stat -c %U "/proc/$(svc_pid)")" = "$INTERNAL_NAME"
if [ "$INIT_MODE" = openrc ]; then
  check 'OpenRC init script uses native header' grep -q '^#!/sbin/openrc-run' "$unit_file"
  check 'OpenRC init script is executable' test -x "$unit_file"
fi

echo '=== restart, stop, start ==='
old_pid=$(svc_pid)
"$PROJECT_NAME" --service restart
check 'service remains active after restart' wait_for 60 svc_active
check 'health returns after restart' wait_for 90 health_up
check 'restart changes service pid' test "$(svc_pid)" != "$old_pid"
"$PROJECT_NAME" --service stop
check 'service stops' wait_for 60 svc_stopped
check_not 'health port closes while stopped' curl -q -LSsf --max-time 3 "$(health_url)"
"$PROJECT_NAME" --service start
check 'service starts' wait_for 60 svc_active
check 'health returns after start' wait_for 90 health_up

echo '=== public application routes ==='
base="http://127.0.0.1:$(port)"
for path in / /random /quotes/1 /server/about /server/help /server/help/mcp /server/privacy /server/terms /server/dpo /server/security /server/contact /server/healthz /server/preferences /server/preferences/sync /server/preferences/tokens /server/docs/swagger /server/docs/graphql; do
  code=$(curl -q -LSs -o /dev/null -w '%{http_code}' -H 'Accept: text/html' "$base$path" || true)
  [ "$code" = 200 ] || fail "$path returns HTML 200 (got $code)"
  content_type=$(curl -q -LSs -o /dev/null -w '%{content_type}' -H 'Accept: text/plain' "$base$path" || true)
  [[ "$content_type" == text/plain* ]] || fail "$path returns text/plain (got $content_type)"
done
for path in /api/v1 /api/v1/categories /api/v1/quotes /api/v1/quotes/random /api/v1/quotes/1 /api/v1/server/healthz /api/v1/server/healthz.txt /api/v1/server/about /api/v1/server/privacy /api/v1/server/terms /api/v1/server/help /api/v1/server/help/mcp /api/v1/server/dpo /api/v1/server/security /api/v1/server/contact; do
  code=$(curl -q -LSs -o /dev/null -w '%{http_code}' "$base$path" || true)
  [ "$code" = 200 ] || fail "$path returns JSON 200 (got $code)"
  content_type=$(curl -q -LSs -o /dev/null -w '%{content_type}' -H 'Accept: text/plain' "$base$path" || true)
  [[ "$content_type" == text/plain* ]] || fail "$path returns text/plain (got $content_type)"
done
check 'unknown web route renders 404' test "$(curl -q -LSs -o /dev/null -w '%{http_code}' -H 'Accept: text/html' "$base/not-a-route")" = 404

echo '=== Tor integration ==='
check 'Tor binary installed' command -v tor
check 'Tor enabled' test "$(overlay tor enabled)" = true
case "$(overlay tor status)" in disabled|starting|healthy|unavailable) ;; *) fail 'Tor status uses documented value' ;; esac
for ((i=0; i<${TOR_WAIT:-300}; i++)); do [ "$(overlay tor status)" = healthy ] && break; sleep 1; done
if [ "$(overlay tor status)" = healthy ]; then
  [[ "$(overlay tor hostname)" =~ ^[a-z2-7]{56}\.onion$ ]] || fail 'Tor hostname is a v3 onion address'
  check 'Tor reports running' test "$(overlay tor running)" = true
  check 'Tor health is ok' test "$(health | jq -r '.checks.tor')" = ok
  tor_config="/etc/${INTERNAL_ORG}/${INTERNAL_NAME}/tor"
  tor_data="/var/lib/${INTERNAL_ORG}/${INTERNAL_NAME}/tor"
  check 'Tor hostname persisted' test -s "$tor_data/site/hostname"
  for directory in "$tor_config" "$tor_data" "$tor_data/site"; do
    check "$directory is mode 0700" test "$(stat -c %a "$directory")" = 700
  done
else
  [ "${REQUIRE_OVERLAY:-0}" != 1 ] || fail 'Tor did not become healthy before timeout'
  echo 'SKIP: Tor bootstrap did not complete; enabling/status contract still checked' >&2
fi
tor_binaries=()
for tor_binary in /usr/bin/tor /usr/sbin/tor /usr/local/bin/tor /opt/homebrew/bin/tor "$(command -v tor)"; do
  if [ -e "$tor_binary" ] || [ -L "$tor_binary" ]; then
    mv "$tor_binary" "${tor_binary}.hidden"
    tor_binaries+=("$tor_binary")
  fi
done
"$PROJECT_NAME" --service restart
check 'service returns after Tor binary is hidden' wait_for 90 health_up
check 'Tor is disabled when its binary is absent' test "$(overlay tor enabled)" = false
check 'Tor status is disabled without its binary' test "$(overlay tor status)" = disabled
check 'Tor hostname is empty without its binary' test -z "$(overlay tor hostname)"
check 'Tor checks omitted without its binary' test "$(health | jq '(.checks | has("tor"))')" = false
for tor_binary in "${tor_binaries[@]}"; do mv "${tor_binary}.hidden" "$tor_binary"; done
"$PROJECT_NAME" --service restart
check 'service returns after restoring Tor binary' wait_for 90 health_up

echo '=== I2P integration ==='
check 'i2pd binary installed' command -v i2pd
check 'I2P disabled by default on a system container' test "$(overlay i2p enabled)" = false
check 'I2P status disabled by default' test "$(overlay i2p status)" = disabled
install_dir="/etc/${INTERNAL_ORG}/${INTERNAL_NAME}/server.d"
mkdir -p "$install_dir"
printf 'i2p:\n  enabled: true\n' > "$install_dir/50-i2p.yml"
chown "$INTERNAL_NAME:$INTERNAL_NAME" "$install_dir" "$install_dir/50-i2p.yml"
chmod 0700 "$install_dir"; chmod 0600 "$install_dir/50-i2p.yml"
"$PROJECT_NAME" --service restart
check 'I2P enabled by drop-in' wait_for 60 i2p_enabled
case "$(overlay i2p status)" in starting|healthy|unavailable) ;; *) fail 'I2P enabled state uses documented status' ;; esac
for ((i=0; i<${I2P_WAIT:-600}; i++)); do
  [ "$(overlay i2p status)" = healthy ] && break
  if ! health_up; then
    echo 'FAIL: API health was lost while waiting for I2P bootstrap' >&2
    tail -n 80 "/var/log/${INTERNAL_ORG}/${INTERNAL_NAME}/server.log" "/var/log/${INTERNAL_ORG}/${INTERNAL_NAME}/error.log" >&2 || true
    fail 'API remains healthy while I2P bootstraps'
    break
  fi
  sleep 1
done
if [ "$(overlay i2p status)" = healthy ]; then
  [[ "$(overlay i2p hostname)" =~ ^[a-z2-7]{52}\.b32\.i2p$ ]] || fail 'I2P hostname is a b32 address'
  check 'I2P reports running' test "$(overlay i2p running)" = true
  check 'I2P destination key persisted' sh -c "find '/var/lib/${INTERNAL_ORG}/${INTERNAL_NAME}/i2p/site' -type f -size +0 | grep -q ."
else
  [ "${REQUIRE_OVERLAY:-0}" != 1 ] || fail 'I2P did not become healthy before timeout'
  echo 'SKIP: I2P bootstrap did not complete; enabling/status contract still checked' >&2
fi
i2pd_binary=$(command -v i2pd)
mv "$i2pd_binary" "${i2pd_binary}.hidden"
if ! "$PROJECT_NAME" --service restart; then
  fail 'service restart command succeeds after hiding I2P provider'
fi
if ! wait_for 90 health_up; then
  echo 'FAIL: API did not return after hiding I2P provider' >&2
  tail -n 80 "/var/log/${INTERNAL_ORG}/${INTERNAL_NAME}/server.log" "/var/log/${INTERNAL_ORG}/${INTERNAL_NAME}/error.log" >&2 || true
  fail 'service returns with I2P provider hidden'
fi
check 'I2P disabled when provider is absent' test "$(overlay i2p enabled)" = false
check 'I2P status disabled without provider' test "$(overlay i2p status)" = disabled
check 'I2P provider none without provider' test "$(overlay i2p provider)" = none
check 'I2P checks omitted without provider' test "$(health | jq '(.checks | has("i2p"))')" = false
mv "${i2pd_binary}.hidden" "$i2pd_binary"
rm -f "/etc/${INTERNAL_ORG}/${INTERNAL_NAME}/server.d/50-i2p.yml"
"$PROJECT_NAME" --service restart
check 'I2P returns to the system-container default after removing drop-in' wait_for 90 i2p_disabled
if health | grep -Eq '/(etc|var|home|config|data)/'; then fail 'health response does not leak filesystem paths'; fi
[ "$failures" -eq 0 ] || { echo "$failures full-app check(s) failed" >&2; exit 1; }
REMOTE_MAIN
)

remote_after=$(
  cat <<'REMOTE_AFTER'
echo '=== reboot persistence ==='
check 'service remains enabled after reboot' svc_enabled
check 'service starts after reboot' wait_for 120 svc_active
check 'health returns after reboot' wait_for 120 health_up
echo '=== disable and reinstall ==='
"$PROJECT_NAME" --service --disable
check_not 'service is disabled' svc_enabled
check 'service stopped after disable' wait_for 60 svc_stopped
check 'service file kept after disable' test -f "$unit_file"
"$PROJECT_NAME" --service --install
check 'service enabled after reinstall' svc_enabled
check 'service active after reinstall' wait_for 60 svc_active
printf 'y\n' | "$PROJECT_NAME" --service --uninstall
check_not 'service file removed after uninstall' test -e "$unit_file"
check_not 'service disabled after uninstall' svc_enabled
check_not 'service stopped after uninstall' svc_active
check_not 'service data directory removed after uninstall' test -e "/var/lib/${INTERNAL_ORG}/${INTERNAL_NAME}"
[ "$failures" -eq 0 ] || { echo "$failures lifecycle check(s) failed" >&2; exit 1; }
REMOTE_AFTER
)

remote() {
  local container=$1 init=$2
  shift 2
  printf '%s\n' "$@" | timeout "$incus_run_timeout" incus exec "$container" -- env \
    INIT_MODE="$init" PROJECT_NAME="$project_name" PROJECT_ORG="$project_org" \
    INTERNAL_NAME="$internal_name" INTERNAL_ORG="$internal_org" \
    REQUIRE_OVERLAY="${REQUIRE_OVERLAY:-0}" TOR_WAIT="${TOR_WAIT:-300}" \
    I2P_WAIT="${I2P_WAIT:-600}" bash -s
}

wait_boot() {
  local container=$1 init=$2 attempt state
  for ((attempt = 0; attempt < 90; attempt++)); do
    if iexec "$incus_op_timeout" "$container" true >/dev/null 2>&1; then break; fi
    sleep 1
  done
  if ! iexec "$incus_op_timeout" "$container" true >/dev/null 2>&1; then
    echo "ERROR: $container did not become ready" >&2
    return 1
  fi
  if [ "$init" = systemd ]; then
    for ((attempt = 0; attempt < 90; attempt++)); do
      state=$(iexec "$incus_op_timeout" "$container" systemctl is-system-running 2>/dev/null || true)
      [ -n "$state" ] && [ "$state" != starting ] && break
      sleep 1
    done
  else
    for ((attempt = 0; attempt < 60; attempt++)); do
      iexec "$incus_op_timeout" "$container" test -d /run/openrc && break
      sleep 1
    done
  fi
}

run_mode() {
  local init=$1 image container
  if [ "$init" = systemd ]; then image=images:debian/trixie; else image=images:alpine/3.24; fi
  container="${container_prefix}-${init}"
  containers+=("$container")
  echo "=== Launching $init container $container from $image ==="
  timeout "$incus_op_timeout" incus launch "$image" "$container" \
    -c limits.cpu="$incus_cpus" -c limits.memory="$incus_mem" \
    -c limits.cpu.priority="$incus_cpu_priority"
  wait_boot "$container" "$init"
  if [ "$init" = systemd ]; then
    iexec "$incus_install_timeout" "$container" bash -c 'apt-get update -qq && DEBIAN_FRONTEND=noninteractive apt-get install -y -qq bash curl jq file tor i2pd tzdata ca-certificates' >/dev/null
    iexec "$incus_op_timeout" "$container" systemctl disable --now tor.service tor@default.service i2pd.service >/dev/null 2>&1 || true
  else
    # The retry loop runs inside the guest, so its counter must remain literal in the host shell.
    # shellcheck disable=SC2016
    iexec "$incus_install_timeout" "$container" sh -c 'for attempt in 1 2 3 4 5; do apk update && apk add --no-cache bash curl jq file tor i2pd tzdata ca-certificates && exit 0; sleep $((attempt * 3)); done; exit 1' >/dev/null
    iexec "$incus_op_timeout" "$container" sh -c 'rc-service tor stop; rc-service i2pd stop; rc-update del tor; rc-update del i2pd' >/dev/null 2>&1 || true
  fi
  incus file push "$bin_dir/$project_name" "$container/usr/local/bin/"
  iexec "$incus_op_timeout" "$container" chmod +x "/usr/local/bin/$project_name"
  if [ -f "$bin_dir/$project_name-cli" ]; then
    incus file push "$bin_dir/$project_name-cli" "$container/usr/local/bin/"
    iexec "$incus_op_timeout" "$container" chmod +x "/usr/local/bin/$project_name-cli"
  fi
  remote "$container" "$init" "$remote_lib" "$remote_main"
  echo "=== Restarting $container for persistence checks ==="
  timeout "$incus_op_timeout" incus restart "$container"
  wait_boot "$container" "$init"
  remote "$container" "$init" "$remote_lib" "$remote_after"
}

for init in $modes; do run_mode "$init"; done
echo "Incus tests completed successfully ($modes)"
