#!/usr/bin/env bash
# @@License : WTFPL
set -eo pipefail

project_dir=$(git rev-parse --show-toplevel 2>/dev/null) || {
  echo 'ERROR: tests/e2e.sh must run inside the repository' >&2
  exit 2
}
cd "$project_dir"
project_name=$(sed -n 's/^project_name:[[:space:]]*//p' "$project_dir/IDEA.md" 2>/dev/null | head -n1 | tr -d '[:space:]')
project_org=$(sed -n 's/^project_org:[[:space:]]*//p' "$project_dir/IDEA.md" 2>/dev/null | head -n1 | tr -d '[:space:]')
internal_name=${INTERNAL_NAME:-$(sed -n 's/^internal_name:[[:space:]]*//p' "$project_dir/IDEA.md" 2>/dev/null | head -n1 | tr -d '[:space:]')}
project_name=${project_name:-$(basename "$project_dir")}
project_org=${project_org:-$(git -C "$project_dir" remote get-url origin 2>/dev/null | sed -E 's|.*/([^/]+)/[^/]+(\.git)?$|\1|')}
project_org=${project_org:-$(basename "$(dirname "$project_dir")")}
internal_name=${internal_name:-$project_name}

for tool in docker make; do
  if ! command -v "$tool" >/dev/null 2>&1; then
    echo "ERROR: $tool is required by tests/e2e.sh" >&2
    exit 69
  fi
done
if ! docker info >/dev/null 2>&1; then
  echo 'ERROR: Docker daemon is unavailable' >&2
  exit 69
fi

project_tmp_dir=${TMPDIR:-$HOME/.local/tmp}/$project_org/$internal_name
mkdir -p "$project_tmp_dir/runs" "$project_tmp_dir/go/mod" "$project_tmp_dir/go/build"
task_dir=$(mktemp -d "$project_tmp_dir/runs/${internal_name}-XXXXXX")
chmod 0700 "$task_dir"
mkdir -p "$task_dir/config" "$task_dir/data" "$task_dir/artifacts/tmp" "$task_dir/releases"

bin_dir=${E2E_BIN_DIR:-$task_dir/binaries}
case "$bin_dir" in /*) ;; *) bin_dir="$project_dir/$bin_dir" ;; esac
mkdir -p "$bin_dir"
go_cache=${GO_CACHE:-$project_tmp_dir/go/mod}
go_build=${GO_BUILD:-$project_tmp_dir/go/build}
mkdir -p "$go_cache" "$go_build"

suffix=$(od -An -N4 -tx1 /dev/urandom | tr -d ' \n')
network="${project_name}-${suffix}-network"
browser="${project_name}-${suffix}-chrome"
runner="${project_name}-${suffix}-e2e"
network_created=0
browser_created=0
runner_created=0

cleanup() {
  local status=$?
  if [ "$runner_created" -eq 1 ]; then
    docker stop --time 10 "$runner" >/dev/null 2>&1 || true
    docker rm "$runner" >/dev/null 2>&1 || true
  fi
  if [ "$browser_created" -eq 1 ]; then
    docker stop --time 10 "$browser" >/dev/null 2>&1 || true
    docker rm "$browser" >/dev/null 2>&1 || true
  fi
  if [ "$network_created" -eq 1 ]; then docker network rm "$network" >/dev/null 2>&1 || true; fi
  if [ "$status" -eq 0 ]; then
    rm -r -- "$task_dir"
  else
    echo "E2E failure artifacts preserved at $task_dir/artifacts" >&2
  fi
  return "$status"
}
trap cleanup EXIT INT TERM

if [ "${E2E_SKIP_BUILD:-0}" = 1 ]; then
  echo "Using prebuilt $project_name binaries from $bin_dir..."
else
  echo "Building $project_name binaries with the Docker Go toolchain..."
  make build BINDIR="$bin_dir" RELDIR="$task_dir/releases" GO_CACHE="$go_cache" GO_BUILD="$go_build"
fi
if [ ! -x "$bin_dir/$project_name" ]; then
  echo "ERROR: expected executable $bin_dir/$project_name" >&2
  exit 1
fi

echo 'Prefetching the tagged browser-suite modules before isolating its network...'
docker run --rm --name "${project_name}-${suffix}-modules" \
  -v "$project_dir:/src:ro" -v "$go_cache:/usr/local/share/go/pkg/mod" \
  -v "$go_build:/usr/local/share/go/cache" -w /src \
  -e GOFLAGS=-buildvcs=false -e GOMODCACHE=/usr/local/share/go/pkg/mod \
  -e GOCACHE=/usr/local/share/go/cache casjaysdev/go:latest go mod download

docker network create --internal "$network" >/dev/null
network_created=1
echo 'Starting the disposable headless Chromium sidecar...'
browser_created=1
docker run -d --name "$browser" --network "$network" \
  --memory=2g --cpus=2 \
  chromedp/headless-shell:latest >/dev/null
browser_ip=$(docker inspect --format '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "$browser")

echo 'Running SSR, no-JavaScript browser, and full browser tiers in Docker...'
runner_created=1
docker run -d --name "$runner" --network "$network" --memory=3g --cpus=2 \
  -v "$project_dir:/src:ro" -v "$bin_dir:/app/bin:ro" \
  -v "$task_dir/config:/config" -v "$task_dir/data:/data" \
  -v "$task_dir/artifacts:/artifacts" \
  -v "$go_cache:/usr/local/share/go/pkg/mod" \
  -v "$go_build:/usr/local/share/go/cache" \
  -e GOMODCACHE=/usr/local/share/go/pkg/mod -e GOCACHE=/usr/local/share/go/cache \
  -w /src casjaysdev/go:latest sleep infinity >/dev/null
runner_ip=$(docker inspect --format '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "$runner")
go_test_args=(-tags e2e -count=1 -timeout=30m -v)
if [ -n "${E2E_TEST_PATTERN:-}" ]; then go_test_args+=(-run "$E2E_TEST_PATTERN"); fi
docker exec "$runner" env \
  CGO_ENABLED=0 GOFLAGS=-buildvcs=false \
  TMPDIR=/artifacts/tmp \
  E2E_BINARY="/app/bin/$project_name" \
  E2E_CDP="http://${browser_ip}:9222" \
  E2E_ARTIFACTS=/artifacts E2E_BASE_URL=http://127.0.0.1 \
  E2E_BROWSER_BASE_URL="http://${runner_ip}" \
  E2E_LAYOUT_PATH="${E2E_LAYOUT_PATH:-}" \
  go test "${go_test_args[@]}" ./tests/e2e/...

echo 'Browser E2E suite passed (SSR, no-JS, and full-JS tiers).'
