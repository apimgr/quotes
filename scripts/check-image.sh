#!/bin/sh
# @@Version : 202611270000-git
# @@License : WTFPL
set -eu

__usage() {
  printf 'Usage: %s IMAGE\n' "${0##*/}" >&2
}

if [ "$#" -ne 1 ]; then
  __usage
  exit 64
fi

SCRIPTNAME_IMAGE=$1
SCRIPTNAME_REQUIRE_OVERLAY=${REQUIRE_OVERLAY:-0}
case "$SCRIPTNAME_REQUIRE_OVERLAY" in
  0 | 1) ;;
  *)
    printf 'ERROR: REQUIRE_OVERLAY must be 0 or 1.\n' >&2
    exit 64
    ;;
esac

if ! command -v docker >/dev/null 2>&1 || ! docker info >/dev/null 2>&1; then
  printf 'ERROR: Docker CLI and daemon are required.\n' >&2
  exit 69
fi

SCRIPTNAME_SUFFIX=
for SCRIPTNAME_BYTE in $(od -An -N4 -tx1 /dev/urandom); do
  SCRIPTNAME_SUFFIX="${SCRIPTNAME_SUFFIX}${SCRIPTNAME_BYTE}"
done
SCRIPTNAME_CONTAINER="quotes-${SCRIPTNAME_SUFFIX}"

__cleanup() {
  docker rm -f "$SCRIPTNAME_CONTAINER" >/dev/null 2>&1 || true
}
trap __cleanup EXIT

printf 'Checking required commands in %s...\n' "$SCRIPTNAME_IMAGE"
docker run --rm --no-healthcheck --name "$SCRIPTNAME_CONTAINER" --entrypoint sh "$SCRIPTNAME_IMAGE" -c \
  'for c in bash curl tor i2pd tini; do command -v "$c" || exit 1; done'

printf 'Starting image for Tor health check...\n'
docker run --rm --no-healthcheck --detach --name "$SCRIPTNAME_CONTAINER" "$SCRIPTNAME_IMAGE" >/dev/null

SCRIPTNAME_STARTUP_TIMEOUT=${IMAGE_STARTUP_TIMEOUT:-60}
SCRIPTNAME_BOOTSTRAP_TIMEOUT=${TOR_BOOTSTRAP_TIMEOUT:-180}
SCRIPTNAME_ELAPSED=0
SCRIPTNAME_STARTED=0
while [ "$SCRIPTNAME_ELAPSED" -lt "$SCRIPTNAME_STARTUP_TIMEOUT" ]; do
  if SCRIPTNAME_RESPONSE=$(docker exec "$SCRIPTNAME_CONTAINER" sh -c \
    "curl -q -LSsf -H 'Accept: application/json' http://127.0.0.1/server/healthz" 2>/dev/null); then
    SCRIPTNAME_STARTED=1
    break
  fi
  sleep 2
  SCRIPTNAME_ELAPSED=$((SCRIPTNAME_ELAPSED + 2))
done

if [ "$SCRIPTNAME_STARTED" != 1 ]; then
  printf 'ERROR: /server/healthz did not respond within %ss.\n' "$SCRIPTNAME_STARTUP_TIMEOUT" >&2
  exit 1
fi

SCRIPTNAME_ELAPSED=0
while :; do
  SCRIPTNAME_TOR_STATUS=$(printf '%s\n' "$SCRIPTNAME_RESPONSE" | awk '
    /"tor"[[:space:]]*:/ { in_tor = 1; next }
    in_tor && /"status"[[:space:]]*:/ {
      line = $0
      sub(/^.*"status"[[:space:]]*:[[:space:]]*"/, "", line)
      sub(/".*$/, "", line)
      print line
      exit
    }
    in_tor && /}/ { exit }
  ')
  case "$SCRIPTNAME_TOR_STATUS" in
    healthy)
      printf 'Image contract passed: Tor became healthy.\n'
      exit 0
      ;;
    starting | unavailable) ;;
    error)
      printf 'ERROR: Tor reported error.\n' >&2
      exit 1
      ;;
    *)
      printf 'ERROR: health response has an unexpected Tor status: %s\n' "${SCRIPTNAME_TOR_STATUS:-missing}" >&2
      exit 1
      ;;
  esac

  if [ "$SCRIPTNAME_ELAPSED" -ge "$SCRIPTNAME_BOOTSTRAP_TIMEOUT" ]; then
    if [ "$SCRIPTNAME_REQUIRE_OVERLAY" = 1 ]; then
      printf 'ERROR: Tor did not become healthy within %ss (REQUIRE_OVERLAY=1).\n' "$SCRIPTNAME_BOOTSTRAP_TIMEOUT" >&2
      exit 1
    fi
    printf 'SKIP: no outbound network; Tor status remained %s after %ss.\n' "$SCRIPTNAME_TOR_STATUS" "$SCRIPTNAME_BOOTSTRAP_TIMEOUT" >&2
    exit 0
  fi

  sleep 2
  SCRIPTNAME_ELAPSED=$((SCRIPTNAME_ELAPSED + 2))
  SCRIPTNAME_RESPONSE=$(docker exec "$SCRIPTNAME_CONTAINER" sh -c \
    "curl -q -LSsf -H 'Accept: application/json' http://127.0.0.1/server/healthz") || {
    printf 'ERROR: /server/healthz stopped responding during Tor bootstrap.\n' >&2
    exit 1
  }
done
