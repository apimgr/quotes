#!/bin/sh
set -eu

export TZ="${TZ:-America/New_York}"
export CONFIG_DIR="${CONFIG_DIR:-/config/quotes}"
export DATA_DIR="${DATA_DIR:-/data/quotes}"
export LOG_DIR="${LOG_DIR:-/data/log/quotes}"
export DATABASE_DIR="${DATABASE_DIR:-/data/db/sqlite}"

set -- /usr/local/bin/quotes --address "${LISTEN:-::}" --port "${PORT:-80}" "$@"
case "${DEBUG:-false}" in
  1 | [Tt][Rr][Uu][Ee] | [Yy] | [Yy][Ee][Ss] | [Oo][Nn] | [Ee][Nn][Aa][Bb][Ll][Ee] | [Ee][Nn][Aa][Bb][Ll][Ee][Dd] | [Oo][Uu][Ii])
    set -- "$@" --debug
    ;;
esac

exec "$@"
