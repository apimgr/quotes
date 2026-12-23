#!/usr/bin/env bash
# shellcheck shell=bash
# - - - - - - - - - - - - - - - - - - - - - - - - -
##@Version           :  202611242202-git
# @@Author           :  apimgr
# @@Contact          :  https://github.com/apimgr
# @@License          :  WTFPL
# @@ReadME            :  README.md
# @@Copyright        :  Copyright (c) 2026 apimgr
# @@Created          :  Tuesday, November 24, 2026 22:02 EST
# @@File             :  verify-licenses.sh
# @@Description      :  Check shipped dependency licenses and generate a temporary license report.
# @@Changelog        :  Follow the reviewed override and shipped-package scan policy.
# @@Other            :  Run inside casjaysdev/go:latest; output remains in a temp directory.
# @@Resource         :  https://github.com/google/go-licenses
# @@Terminal App     :  no
# @@sudo/root        :  no
# @@Template         :  shell/bash
# - - - - - - - - - - - - - - - - - - - - - - - - -
# shellcheck disable=SC1001,SC1003,SC2001,SC2003,SC2016,SC2031,SC2090,SC2115,SC2120,SC2155,SC2199,SC2229,SC2317,SC2329
# - - - - - - - - - - - - - - - - - - - - - - - - -
APPNAME="${0##*/}"
VERSION="202611242202-git"
RUN_USER="${USER:-$(id -un)}"
SET_UID="${UID:-$(id -u)}"
set -eo pipefail

__help() {
  printf '%s %s\nUsage: %s [-h|--help|-V|--version]\n' "$APPNAME" "$VERSION" "$APPNAME"
  printf 'Run from the project root inside casjaysdev/go:latest to scan shipped Go dependency licenses.\n'
  printf 'TMPDIR overrides the OS temporary directory used for the protected report.\n'
  printf 'Current user: %s (UID %s).\n' "$RUN_USER" "$SET_UID"
}

case "${1:-}" in
  "") ;;
  -h | --help)
    __help
    exit 0
    ;;
  -V | --version)
    printf '%s %s\n' "$APPNAME" "$VERSION"
    exit 0
    ;;
  *)
    printf 'ERROR: Unknown argument: %s. Run %s --help.\n' "$1" "$APPNAME" >&2
    exit 64
    ;;
esac

if ! command -v go-licenses >/dev/null 2>&1; then
  printf 'ERROR: go-licenses not found; run inside casjaysdev/go:latest.\n' >&2
  exit 69
fi

printf 'Scanning dependency licenses...\n'
MODULE_PATH=$(go list -m)
INTERNAL_NAME="${MODULE_PATH##*/}"
PROJECT_ORG=$(printf '%s\n' "$MODULE_PATH" | awk -F/ '{if (NF >= 2) print $(NF-1); else print $1}')
LICENSE_ARGS=()
if [ -f .github/license-overrides.txt ]; then
  while read -r module _spdx _note; do
    case "$module" in
      "" | \#*) continue ;;
    esac
    LICENSE_ARGS+=(--ignore "$module")
  done <.github/license-overrides.txt
fi
GUI_GOFLAGS="${GOFLAGS:+$GOFLAGS }-tags=gui"
scan_licenses() {
  go-licenses csv ./src/... "${LICENSE_ARGS[@]}"
  GOFLAGS="$GUI_GOFLAGS" go-licenses csv ./src/... "${LICENSE_ARGS[@]}"
}
save_licenses() {
  go-licenses save ./src/... "${LICENSE_ARGS[@]}" --save_path="$LICDIR/third_party_licenses/default"
  GOFLAGS="$GUI_GOFLAGS" go-licenses save ./src/... "${LICENSE_ARGS[@]}" --save_path="$LICDIR/third_party_licenses/gui"
}
licenses=$(scan_licenses | sort -u)
licenses="$licenses"$'\n'"$(awk 'NF && $1 !~ /^#/ { print $1 "," $2 }' .github/license-overrides.txt 2>/dev/null || true)"
if printf '%s\n' "$licenses" | grep -iE 'GPL|AGPL|LGPL'; then
  printf 'ERROR: Copyleft license detected.\nRemove the dependency or find an alternative.\n' >&2
  exit 1
fi

printf 'All detected licenses are compatible.\n'

PROJECT_TMP_DIR="${TMPDIR:-$HOME/.local/tmp}/${PROJECT_ORG}/${INTERNAL_NAME}"
mkdir -p "$PROJECT_TMP_DIR/runs"
umask 077
LICDIR=$(mktemp -d "$PROJECT_TMP_DIR/runs/${INTERNAL_NAME}-XXXXXX")
trap 'rm -r -- "$LICDIR"' EXIT

scan_licenses | sort -u >"${LICDIR}/licenses.csv"
awk 'NF && $1 !~ /^#/ { print $1 "," $2 }' .github/license-overrides.txt 2>/dev/null >>"${LICDIR}/licenses.csv" || true
save_licenses

printf 'Temporary license report generated:\n'
cat "${LICDIR}/licenses.csv"
printf '\nNext steps:\n1. Review the report above.\n2. Update LICENSE.md for new dependencies; this report is deleted when the script exits.\n'

# ex: ts=2 sw=2 et filetype=sh
