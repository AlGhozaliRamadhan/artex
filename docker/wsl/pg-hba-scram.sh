#!/bin/sh
# Postgres runs on the host network (see docker-compose.wsl.yml and
# compose.podman.yml), so the agent executor's TCP connections to
# 127.0.0.1:5432 arrive from 127.0.0.1/::1.
#
# The image's pg_hba.conf trusts those two loopback ranges. Setting
# POSTGRES_HOST_AUTH_METHOD=scram-sha-256 only rewrites the catch-all
# "host all all all" rule, which sits *after* them, so loopback stays
# passwordless and an agent process can open a superuser session as the
# server's own user. That is what the startup isolation self-test rejects
# ("opened a database session ... without the server's password").
#
# This runs from /docker-entrypoint-initdb.d on a fresh pgdata volume, before
# the real server starts, so the patched file is the one it reads.
set -eu

hba="${PGDATA:?PGDATA is not set}/pg_hba.conf"

sed -i -E \
  's/^(host[[:space:]]+[^[:space:]]+[[:space:]]+[^[:space:]]+[[:space:]]+[^[:space:]]+[[:space:]]+)trust([[:space:]]*)$/\1scram-sha-256\2/' \
  "$hba"

echo "pg_hba.conf: host rules now require scram-sha-256"
grep -E '^host' "$hba" || true
