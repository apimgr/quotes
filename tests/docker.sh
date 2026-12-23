#!/usr/bin/env bash
# @@License : WTFPL
set -eo pipefail

if ! command -v docker >/dev/null 2>&1; then
  echo "ERROR: docker not found: tests/docker.sh requires Docker" >&2
  exit 69
fi
if ! docker info >/dev/null 2>&1; then
  echo "ERROR: Docker daemon is unavailable" >&2
  exit 69
fi

project_dir=$(git rev-parse --show-toplevel 2>/dev/null || pwd)
project_name=$(sed -n 's/^project_name:[[:space:]]*//p' "$project_dir/IDEA.md" 2>/dev/null | head -n1 | tr -d '[:space:]')
project_org=$(sed -n 's/^project_org:[[:space:]]*//p' "$project_dir/IDEA.md" 2>/dev/null | head -n1 | tr -d '[:space:]')
internal_name=${INTERNAL_NAME:-$(sed -n 's/^internal_name:[[:space:]]*//p' "$project_dir/IDEA.md" 2>/dev/null | head -n1 | tr -d '[:space:]')}
project_name=${project_name:-$(basename "$project_dir")}
project_org=${project_org:-$(git -C "$project_dir" remote get-url origin 2>/dev/null | sed -E 's|.*/([^/]+)/[^/]+(\.git)?$|\1|')}
project_org=${project_org:-$(basename "$(dirname "$project_dir")")}
internal_name=${internal_name:-$project_name}
project_tmp_dir=${TMPDIR:-$HOME/.local/tmp}/$project_org/$internal_name
mkdir -p "$project_tmp_dir/runs" "$project_tmp_dir/go/mod" "$project_tmp_dir/go/build"
build_dir=$(mktemp -d "$project_tmp_dir/runs/${internal_name}-XXXXXX")
source_dir=$build_dir/source
bin_relative=${BINDIR:-binaries}
case "$bin_relative" in
  /* | .. | ../* | */.. | */../*)
    echo "ERROR: BINDIR must remain inside the isolated test workspace" >&2
    exit 64
    ;;
esac
bin_dir=$source_dir/$bin_relative
go_cache=${GO_CACHE:-$project_tmp_dir/go/mod}
go_build=${GO_BUILD:-$project_tmp_dir/go/build}
version=${VERSION:-$(cat "$project_dir/release.txt" 2>/dev/null || true)}
commit_id=$(git -C "$project_dir" rev-parse --short=7 HEAD)
version=${version:-$commit_id}
mkdir -p "$go_cache" "$go_build/xdg" "$go_build/tmp" "$source_dir"
tar --exclude='./.git' --exclude='./binaries' --exclude='./releases' -cf - -C "$project_dir" . | tar -xf - -C "$source_dir"
cleanup() {
  rm -r -- "$build_dir"
}
trap cleanup EXIT INT TERM

echo "Building $project_name local-platform binaries with the Docker Go toolchain..."
build_epoch=$(date -u +%s)
official_site=${OFFICIAL_SITE:-}
if [ -z "$official_site" ] && [ -r "$source_dir/site.txt" ]; then
  official_site=$(cat "$source_dir/site.txt")
fi
build_ldflags="-X 'main.Version=$version' -X 'main.CommitID=$commit_id' -X 'main.BuildEpoch=$build_epoch' -X 'main.OfficialSite=$official_site'"
build_suffix=$(od -An -N4 -tx1 /dev/urandom | tr -d ' \n')
docker run --rm --no-healthcheck --name "${project_name}-${build_suffix}" \
  -v "$source_dir:/app" -v "$go_cache:/usr/local/share/go/pkg/mod" \
  -v "$go_build:/usr/local/share/go/cache" -w /app \
  -e CGO_ENABLED=0 -e GOFLAGS=-buildvcs=false \
  -e GOMODCACHE=/usr/local/share/go/pkg/mod -e GOCACHE=/usr/local/share/go/cache \
  -e XDG_CACHE_HOME=/usr/local/share/go/cache/xdg -e GOTMPDIR=/usr/local/share/go/cache/tmp \
  -e BUILD_GCFLAGS='all=-N -l' \
  -e BUILD_LDFLAGS="$build_ldflags" -e PROJECT_NAME="$project_name" -e BIN_DIR="$bin_relative" \
  casjaysdev/go:latest sh -c 'set -e; go mod download; GOOS=$(go env GOOS) GOARCH=$(go env GOARCH) go build -buildvcs=false -gcflags "$BUILD_GCFLAGS" -ldflags "$BUILD_LDFLAGS" -o "$BIN_DIR/$PROJECT_NAME" ./src; if [ -d src/client ]; then GOOS=$(go env GOOS) GOARCH=$(go env GOARCH) go build -buildvcs=false -gcflags "$BUILD_GCFLAGS" -ldflags "$BUILD_LDFLAGS" -o "$BIN_DIR/$PROJECT_NAME-cli" ./src/client; fi'
printf 'Built test binaries in %s\n' "$bin_dir"
ls -lh "$bin_dir"

suffix=$(od -An -N4 -tx1 /dev/urandom | tr -d ' \n')
name="${project_name}-test-${suffix}"
mkdir -p "$build_dir/runtime/config" "$build_dir/runtime/data" "$build_dir/runtime/cache" "$build_dir/runtime/log"
test_log=$build_dir/docker-test.log
if timeout -k 30 "${DOCKER_TIMEOUT:-3600}" docker run --rm --no-healthcheck -i --name "$name" \
  --memory="${DOCKER_MEM:-2g}" --cpus="${DOCKER_CPUS:-2}" --cpu-shares="${DOCKER_CPU_SHARES:-256}" \
  -v "$bin_dir:/app:ro" \
  -v "$build_dir/runtime/config:/config" -v "$build_dir/runtime/data:/data" \
  -v "$build_dir/runtime/cache:/cache" -v "$build_dir/runtime/log:/log" \
  -v "$build_dir/runtime/test:/test" \
  alpine:latest sh -s -- "$project_name" >"$test_log" 2>&1 <<'ALPINE_TEST'
set -eu
project=$1
mkdir -p /test
apk add --no-cache curl bash file jq tor i2pd tzdata ca-certificates >/dev/null
failures=0
fail() { echo "FAIL: $*" >&2; failures=$((failures + 1)); }
server="/app/$project"
client="/app/$project-cli"
echo 'Checking server and CLI binaries...'
"$server" --version || fail 'server --version'
"$server" --help >/test/server-help 2>&1 || fail 'server --help'
ls -lh "$server" >/dev/null || fail 'server binary listing'
file "$server" >/dev/null || fail 'server binary info'
cp "$server" "/test/${project}-renamed"
chmod +x "/test/${project}-renamed"
"/test/${project}-renamed" --help >/test/renamed-help 2>&1 || fail 'renamed server --help'
grep -F "${project}-renamed" /test/renamed-help >/dev/null || fail 'renamed binary help uses runtime name'
if [ -x "$client" ]; then
  "$client" --version || fail 'client --version'
  "$client" --help >/test/client-help 2>&1 || fail 'client --help'
  ls -lh "$client" >/dev/null || fail 'client binary listing'
  file "$client" >/dev/null || fail 'client binary info'
  cp "$client" "/test/${project}-cli-renamed"
  chmod +x "/test/${project}-cli-renamed"
  "/test/${project}-cli-renamed" --help >/test/renamed-client-help 2>&1 || fail 'renamed client --help'
  grep -F "${project}-cli-renamed" /test/renamed-client-help >/dev/null || fail 'renamed client help uses runtime name'
fi
echo 'Starting the server for HTTP checks...'
"$server" --config /config/quotes --data /data/quotes --cache /cache/quotes --log /log/quotes --address 127.0.0.1 --port 64580 >/test/server.log 2>&1 &
pid=$!
cleanup_server() {
  kill -TERM "$pid" >/dev/null 2>&1 || true
  state=
  i=0
  while [ "$i" -lt 30 ] && [ -r "/proc/$pid/stat" ]; do
    state=$(awk '{print $3}' "/proc/$pid/stat" 2>/dev/null || true)
    [ "$state" = Z ] && break
    sleep 1
    i=$((i + 1))
  done
  if [ -r "/proc/$pid/stat" ] && [ "$state" != Z ]; then
    kill -KILL "$pid" >/dev/null 2>&1 || true
  fi
  wait "$pid" >/dev/null 2>&1 || true
}
trap cleanup_server EXIT INT TERM
ready=0
i=0
while [ "$i" -lt 30 ]; do
  if curl -q -LSsf http://127.0.0.1:64580/api/v1/server/healthz >/test/health.json; then ready=1; break; fi
  sleep 1
  i=$((i + 1))
done
[ "$ready" -eq 1 ] || fail 'server startup and health JSON'
echo 'Checking generated operator credentials and authentication...'
secret_file=/config/quotes/secrets.yml
if [ -r "$secret_file" ]; then
  token=$(awk '/^server:/ { in_server=1; next } in_server && /^[^[:space:]]/ { exit } in_server && /^[[:space:]]+token:/ { sub(/^[[:space:]]+token:[[:space:]]*/, ""); gsub(/^\"|\"$/, ""); print; exit }' "$secret_file")
  [ -n "$token" ] || fail 'operator token generated in secrets.yml'
  [ "$(stat -c '%a' "$secret_file")" = 600 ] || fail 'secrets.yml has mode 0600'
  umask 077
  printf 'header = "Authorization: Bearer %s"\n' "$token" >/test/mcp-auth.curl
  umask 022
  mcp_body='{"jsonrpc":"2.0","id":1,"method":"tools/list","_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28"}}'
  mcp_url=http://127.0.0.1:64580/api/v1/server/mcp
  curl -q -LSsf --config /test/mcp-auth.curl -H 'Content-Type: application/json' -H 'MCP-Protocol-Version: 2026-07-28' -H 'Mcp-Method: tools/list' -d "$mcp_body" "$mcp_url" >/test/mcp-auth.json || fail 'operator token accepted by MCP'
  grep -F 'quotes_list' /test/mcp-auth.json >/dev/null || fail 'MCP tool list returned'
  if curl -q -LSsf -H 'Content-Type: application/json' -H 'MCP-Protocol-Version: 2026-07-28' -H 'Mcp-Method: tools/list' -d "$mcp_body" "$mcp_url" >/dev/null 2>&1; then
    fail 'MCP rejected missing bearer token'
  fi
  printf 'header = "Authorization: Bearer invalid-token"\n' >/test/mcp-invalid.curl
  if curl -q -LSsf --config /test/mcp-invalid.curl -H 'Content-Type: application/json' -H 'MCP-Protocol-Version: 2026-07-28' -H 'Mcp-Method: tools/list' -d "$mcp_body" "$mcp_url" >/dev/null 2>&1; then
    fail 'MCP rejected invalid bearer token'
  fi
  unset token
  rm -- /test/mcp-auth.curl /test/mcp-invalid.curl
else
  fail 'secrets.yml created at the platform configuration path'
fi
echo 'Checking health, API, and server-rendered pages...'
curl -q -LSsf http://127.0.0.1:64580/api/v1/server/healthz.txt >/test/health.txt || fail 'health text route'
curl -q -LSsf -H 'Accept: application/json' http://127.0.0.1:64580/server/healthz >/dev/null || fail 'health JSON negotiation'
curl -q -LSsf -H 'Accept: text/plain' http://127.0.0.1:64580/server/healthz >/dev/null || fail 'health text negotiation'
curl -q -LSsf -H 'Accept: text/html' http://127.0.0.1:64580/server/healthz >/test/health.html || fail 'health HTML negotiation'
grep -F '<html' /test/health.html >/dev/null || fail 'health HTML document'
curl -q -LSsf -H 'Accept: text/html' http://127.0.0.1:64580/ >/test/home.html || fail 'browser home response'
grep -F 'Quotes' /test/home.html >/dev/null || fail 'server-rendered home content'
for path in /random /quotes/1 /server/about /server/help /server/help/mcp /server/dpo /server/security /server/privacy /server/terms /server/preferences /server/preferences/sync /server/security/policy /server/security/thanks /server/docs/swagger /server/docs/graphql; do
  curl -q -LSsf "http://127.0.0.1:64580$path" >/dev/null || fail "page $path"
done
for path in /.well-known/security.txt /manifest.json /manifest.webmanifest /sw.js /locales/en.json /static/css/common.css; do
  curl -q -LSsf "http://127.0.0.1:64580$path" >/dev/null || fail "static resource $path"
done
curl -q -LSsf http://127.0.0.1:64580/api/v1/quotes/random >/dev/null || fail 'random quote API'
curl -q -LSsf http://127.0.0.1:64580/api/v1/quotes/random.txt >/dev/null || fail 'random quote text API'
curl -q -LSsf http://127.0.0.1:64580/api/v1/categories >/dev/null || fail 'categories API'
curl -q -LSsf 'http://127.0.0.1:64580/api/v1/quotes?limit=5' >/dev/null || fail 'quote list API'
curl -q -LSsf http://127.0.0.1:64580/api/v1/quotes/1 >/dev/null || fail 'quote lookup API'
curl -q -LSsf http://127.0.0.1:64580/api/v1/server/swagger >/dev/null || fail 'OpenAPI JSON route'
curl -q -LSsf http://127.0.0.1:64580/api/v1/server/help/mcp >/dev/null || fail 'MCP help API'
curl -q -LSsf http://127.0.0.1:64580/api/v1/server/preferences >/dev/null || fail 'preferences API'
curl -q -LSsf http://127.0.0.1:64580/api/v1/server/preferences/sync >/dev/null || fail 'preference sync API'
curl -q -LSsf -H 'Content-Type: application/json' -d '{"query":"{ randomQuote { id quote category } }"}' http://127.0.0.1:64580/api/v1/server/graphql >/dev/null || fail 'GraphQL API'
if [ -x "$client" ]; then
  "$client" --server http://127.0.0.1:64580 categories >/test/cli-categories || fail 'CLI categories against running server'
  "$client" --server http://127.0.0.1:64580 random --category programming >/test/cli-random || fail 'CLI random against running server'
fi
echo 'Checking rate limiting and Retry-After...'
rate_headers=/test/rate-limit.headers
rate_hit=0
for i in $(seq 1 300); do
  code=$(curl -q -LSs -D "$rate_headers" -o /dev/null -w '%{http_code}' http://127.0.0.1:64580/api/v1/categories)
  if [ "$code" = 429 ]; then
    rate_hit=1
    break
  fi
done
if [ "$rate_hit" -ne 1 ]; then
  fail 'rate limit returns 429 within 300 requests'
elif ! grep -Eiq '^Retry-After:[[:space:]]*[1-9][0-9]*' "$rate_headers"; then
  fail 'rate-limit response includes a positive Retry-After header'
fi
rm -- "$rate_headers"
cleanup_server
trap - EXIT INT TERM
if [ "$failures" -ne 0 ]; then
  echo "$failures check(s) failed" >&2
  echo 'Server log:' >&2
  sed -E 's/(Operator token \(save this now\): ).*/\1[REDACTED]/' /test/server.log >&2 || true
  find /log -type f -name '*.log' -exec grep -H 'security.rate_limit_exceeded' {} \; >&2 || true
  echo 'Last health response:' >&2
  cat /test/health.json >&2 || true
  echo 'Runtime files:' >&2
  find /config /data /cache /log -maxdepth 4 -type f -printf '%m %p\n' >&2 2>/dev/null || true
  exit 1
fi
echo 'All basic checks passed.'
ALPINE_TEST
then
  cat "$test_log"
else
  run_status=$?
  cat "$test_log" >&2
  exit "$run_status"
fi
