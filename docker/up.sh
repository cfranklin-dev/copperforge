#!/usr/bin/env bash
# Build the Copperforge image and start it with Docker Compose, then wait until
# the container reports healthy and print the URL.
#
# Usage: docker/up.sh [-f|--follow]
#   -f, --follow   follow the container logs after it is up (Ctrl-C to stop
#                  following; the container keeps running)
#
# Works from any directory. Set COMPOSE_PROJECT_NAME to run a separate copy.
set -euo pipefail

DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
compose() { docker compose -f "$DIR/compose.yaml" "$@"; }

follow=false
for arg in "$@"; do
  case "$arg" in
    -f|--follow) follow=true ;;
    -h|--help) sed -n '2,9p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
    *) echo "unknown option: $arg (try --help)" >&2; exit 2 ;;
  esac
done

# First run: create docker/.env from the example and stop so it can be edited.
if [[ ! -f "$DIR/.env" ]]; then
  cp "$DIR/.env.example" "$DIR/.env"
  chmod 600 "$DIR/.env"
  echo "Created docker/.env from docker/.env.example." >&2
  echo "Set AGENTFLOW_ADMIN_PASSWORD (and ANTHROPIC_API_KEY) in it, then run this script again." >&2
  exit 1
fi
if grep -q '^AGENTFLOW_ADMIN_PASSWORD=change-me-to-something-long$' "$DIR/.env"; then
  echo "docker/.env still has the example admin password. Change AGENTFLOW_ADMIN_PASSWORD first." >&2
  exit 1
fi

echo "==> Building and starting (the build also runs the test suite)…"
compose up -d --build

cid="$(compose ps -q agentflow)"
if [[ -z "$cid" ]]; then
  echo "The agentflow container did not start." >&2
  compose logs --tail 50 agentflow >&2 || true
  exit 1
fi

echo -n "==> Waiting for the health check"
status=""
for _ in $(seq 1 90); do
  status="$(docker inspect -f '{{if .State.Health}}{{.State.Health.Status}}{{else}}{{.State.Status}}{{end}}' "$cid" 2>/dev/null || echo missing)"
  case "$status" in
    healthy) break ;;
    unhealthy|exited|dead|missing) break ;;
  esac
  echo -n "."
  sleep 1
done
echo

if [[ "$status" != "healthy" ]]; then
  echo "Copperforge is not healthy (status: ${status:-unknown}). Last log lines:" >&2
  compose logs --tail 50 agentflow >&2 || true
  exit 1
fi

# Report the port actually published on the host (compose.yaml may be edited).
hostport="$(compose port agentflow 8080 2>/dev/null | head -n1 || true)"
port="${hostport##*:}"
echo "==> Copperforge is up: http://127.0.0.1:${port:-8080}"
echo "    Logs:  docker compose -f docker/compose.yaml logs -f agentflow"
echo "    Stop:  docker compose -f docker/compose.yaml stop"

if $follow; then
  compose logs -f agentflow
fi
