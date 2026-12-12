#!/usr/bin/env bash
# Reset Copperforge to a fresh install: stop and remove the container and delete
# its data volume (database, sessions, settings stored in the UI, run history
# and the project git repositories). docker/.env and the built image are kept.
# Remotes that runs were pushed to are not touched.
#
# Usage: docker/reset.sh [--backup] [--yes] [--start]
#   --backup   save the volume to ./agentflow-backup-<timestamp>.tgz first
#   --yes      do not ask for confirmation
#   --start    build and start a fresh instance afterwards (runs up.sh)
#
# Works from any directory. Set COMPOSE_PROJECT_NAME to target a separate copy.
set -euo pipefail

DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
compose() { docker compose -f "$DIR/compose.yaml" "$@"; }

backup=false yes=false start=false
for arg in "$@"; do
  case "$arg" in
    --backup) backup=true ;;
    --yes|-y) yes=true ;;
    --start) start=true ;;
    -h|--help) sed -n '2,13p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
    *) echo "unknown option: $arg (try --help)" >&2; exit 2 ;;
  esac
done

if [[ ! -f "$DIR/.env" ]]; then
  echo "docker/.env is missing, so Compose cannot read the project." >&2
  echo "Create it (cp docker/.env.example docker/.env) and run this again." >&2
  exit 1
fi

project="$(compose config 2>/dev/null | sed -n 's/^name: //p' | head -n1)"
project="${project:-agentflow}"
volume="$(docker volume ls -q \
  --filter "label=com.docker.compose.project=$project" \
  --filter "label=com.docker.compose.volume=agentflow-data")"
container="$(compose ps -aq agentflow 2>/dev/null || true)"

if [[ -z "$volume" && -z "$container" ]]; then
  echo "Nothing to reset: project \"$project\" has no container or data volume."
else
  echo "This permanently deletes Copperforge's state for project \"$project\":"
  [[ -n "$container" ]] && echo "  - container $(docker inspect -f '{{.Name}}' "$container" | sed 's#^/##')"
  [[ -n "$volume" ]] && echo "  - volume $volume (database, run history, settings, project git repositories)"
  echo "docker/.env and the image are kept."

  if ! $yes; then
    if [[ ! -t 0 ]]; then
      echo "Not a terminal; re-run with --yes to confirm." >&2
      exit 1
    fi
    read -r -p "Type \"reset\" to continue: " answer
    if [[ "$answer" != "reset" ]]; then
      echo "Aborted."
      exit 1
    fi
  fi

  if $backup && [[ -n "$volume" ]]; then
    # Stop first so the SQLite files are consistent.
    compose stop agentflow >/dev/null 2>&1 || true
    file="agentflow-backup-$(date +%Y%m%d-%H%M%S).tgz"
    echo "==> Backing up $volume to $PWD/$file"
    docker run --rm -v "$volume":/data:ro -v "$PWD":/backup alpine:3.22 \
      tar czf "/backup/$file" -C /data .
  fi

  echo "==> Removing container and volume"
  compose down --volumes --remove-orphans
  # The volume survives "down" if it was created outside this compose file
  # (or by an older project layout); remove it explicitly.
  if [[ -n "$volume" ]] && docker volume inspect "$volume" >/dev/null 2>&1; then
    docker volume rm "$volume" >/dev/null
  fi
  echo "==> Reset complete."
fi

if $start; then
  exec "$DIR/up.sh"
else
  echo "Start a fresh instance with: docker/up.sh"
fi
