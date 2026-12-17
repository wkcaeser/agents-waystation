#!/usr/bin/env bash
# Reclaim disk space taken by Docker build artifacts.
#
# Repeated `docker compose build` runs (deploys, hotfixes, rollbacks) grow the
# BuildKit cache and leave untagged images behind. On a small host that alone
# can push / past 80% within a day of redeploys.
#
# What this does:
#   1. trims the BuildKit cache to KEEP_BUILD_CACHE (default 3GB);
#   2. removes dangling (untagged) images only — tagged images, including
#      `:rollback-*` tags and everything a container references, are kept.
#
# What this never does: remove containers, images in use, or volumes. Use
# `docker system prune -a` / manual backups if you really need to go further.
#
# Usage:
#   ./deploy/prune-storage.sh                 # default 3GB cache kept
#   KEEP_BUILD_CACHE=5GB ./deploy/prune-storage.sh
#   make docker-prune
set -euo pipefail

KEEP_BUILD_CACHE="${KEEP_BUILD_CACHE:-3GB}"
DOCKER="${DOCKER:-docker}"

log() { printf '[prune-storage] %s\n' "$*"; }
usage() { df -h / | awk 'NR==2{printf "%s used, %s free (%s)\n", $3, $4, $5}'; }

if ! command -v "$DOCKER" >/dev/null 2>&1; then
  log "docker not found; nothing to do"
  exit 0
fi

# Works both for users in the docker group and for sudo-only hosts.
if "$DOCKER" info >/dev/null 2>&1; then
  run_docker() { "$DOCKER" "$@"; }
elif command -v sudo >/dev/null 2>&1 && sudo -n "$DOCKER" info >/dev/null 2>&1; then
  log "using sudo for Docker access"
  run_docker() { sudo -n "$DOCKER" "$@"; }
else
  log "cannot access the Docker daemon (join the docker group or run with sudo); skipping"
  exit 0
fi

before_kb=$(df -Pk / | awk 'NR==2{print $4}')
log "disk before: $(usage)"

log "trimming BuildKit cache (keeping ${KEEP_BUILD_CACHE}) ..."
# --keep-storage lets recent layers survive so incremental rebuilds stay fast.
if ! run_docker builder prune -a -f --keep-storage "$KEEP_BUILD_CACHE" >/dev/null 2>&1; then
  # Older Docker without --keep-storage: full trim, still safe.
  run_docker builder prune -a -f >/dev/null
fi

log "removing dangling images ..."
run_docker image prune -f >/dev/null

after_kb=$(df -Pk / | awk 'NR==2{print $4}')
freed_mib=$(( (after_kb - before_kb) / 1024 ))
log "disk after:  $(usage)"
log "freed ~${freed_mib} MiB"
