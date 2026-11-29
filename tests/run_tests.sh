#!/usr/bin/env bash
# @@License : WTFPL
set -eo pipefail

script_dir=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
if command -v docker >/dev/null 2>&1; then
  echo "Docker detected; running basic tests..."
  exec "$script_dir/docker.sh"
fi

echo "ERROR: docker not found; every test script builds with Docker" >&2
echo "Install Docker: https://docker.com/" >&2
exit 69
