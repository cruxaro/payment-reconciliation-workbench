#!/bin/sh
set -eu

if [ -f .env ]; then
  exit 0
fi

umask 077
{
  printf 'RECONCILE_DB_OWNER_PASSWORD=%s\n' "$(openssl rand -hex 24)"
  printf 'RECONCILE_DB_RUNTIME_PASSWORD=%s\n' "$(openssl rand -hex 24)"
  printf 'RECONCILE_PORT=8074\nRECONCILE_ORIGIN=http://127.0.0.1:8074\n'
} > .env
