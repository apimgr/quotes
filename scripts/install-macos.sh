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
# @@File             :  install-macos.sh
# @@Description      :  Download and install the verified Quotes macOS release.
# @@Changelog        :  Use release checksums and the binary service installer.
# @@TODO             :  None
# @@Other            :  Installs to /usr/local/bin as root or ~/.local/bin as a user.
# @@Resource         :  https://github.com/apimgr/quotes/releases/latest
# @@Terminal App     :  no
# @@sudo/root        :  yes
# @@Template         :  shell/bash
# - - - - - - - - - - - - - - - - - - - - - - - - -
# shellcheck disable=SC1001,SC1003,SC2001,SC2003,SC2016,SC2031,SC2090,SC2115,SC2120,SC2155,SC2199,SC2229,SC2317,SC2329
# - - - - - - - - - - - - - - - - - - - - - - - - -
APPNAME="${0##*/}"
VERSION="202611242202-git"
RUN_USER="${USER:-$(id -un)}"
SET_UID="${UID:-$(id -u)}"
SCRIPT_SRC_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
set -eo pipefail

PROJECT_NAME="quotes"
PROJECT_ORG="apimgr"
INTERNAL_NAME="quotes"
RELEASE_URL="https://github.com/${PROJECT_ORG}/${PROJECT_NAME}/releases/latest/download"
ARCH=""
BIN_DIR=""
INSTALL_TMP=""

__die() {
  printf 'ERROR: %s\n' "$1" >&2
  exit "${2:-1}"
}

__download() {
  local asset="$1"
  local destination="$2"
  curl -q -LSsf "${RELEASE_URL}/${asset}" -o "$destination" || __die "Failed to download ${asset}."
}

__verify_checksum() {
  local asset="$1"
  local expected actual
  expected=$(awk -v asset="./${asset}" '$2 == asset { print $1; found=1; exit } END { if (!found) exit 1 }' "${INSTALL_TMP}/sha256.txt") || __die "No checksum entry for ${asset}."
  if command -v shasum >/dev/null 2>&1; then
    actual=$(shasum -a 256 "${INSTALL_TMP}/${asset}" | awk '{ print $1 }')
  else
    actual=$(sha256 -q "${INSTALL_TMP}/${asset}")
  fi
  [[ "$expected" == "$actual" ]] || __die "Checksum verification failed for ${asset}."
}

__help() {
  printf '%s %s\nUsage: %s [-h|--help|-V|--version]\n' "$APPNAME" "$VERSION" "$APPNAME"
  printf 'Downloads and installs the verified macOS binary for %s.\n' "$RUN_USER"
  printf 'Documentation: %s/../docs/installation.md\n' "$SCRIPT_SRC_DIR"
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
  *) __die "Unknown argument: $1. Run ${APPNAME} --help." ;;
esac

case "$(uname -m)" in
  x86_64 | amd64) ARCH="amd64" ;;
  arm64 | aarch64) ARCH="arm64" ;;
  *) __die "Unsupported macOS architecture: $(uname -m)" ;;
esac

if [[ "$SET_UID" -eq 0 ]]; then
  BIN_DIR="/usr/local/bin"
else
  BIN_DIR="${HOME}/.local/bin"
fi

PROJECT_TMP_DIR="${TMPDIR:-$HOME/.local/tmp}/${PROJECT_ORG}/${INTERNAL_NAME}"
mkdir -p "$PROJECT_TMP_DIR/runs"
umask 077
INSTALL_TMP=$(mktemp -d "$PROJECT_TMP_DIR/runs/${INTERNAL_NAME}-XXXXXX")
trap 'rm -r -- "$INSTALL_TMP"' EXIT

ASSET="${PROJECT_NAME}-darwin-${ARCH}"
__download "$ASSET" "${INSTALL_TMP}/${ASSET}"
__download "sha256.txt" "${INSTALL_TMP}/sha256.txt"
__verify_checksum "$ASSET"

mkdir -p "$BIN_DIR"
install -m 0755 "${INSTALL_TMP}/${ASSET}" "${BIN_DIR}/${PROJECT_NAME}"
xattr -d com.apple.quarantine "${BIN_DIR}/${PROJECT_NAME}" 2>/dev/null || true
printf 'Installed verified binary: %s/%s\n' "$BIN_DIR" "$PROJECT_NAME"

"${BIN_DIR}/${PROJECT_NAME}" --service --install

# ex: ts=2 sw=2 et filetype=sh
