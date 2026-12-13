package deploy

import (
	"context"
	"errors"
	"io"

	"copperforge/internal/compose"
	"copperforge/internal/nodeproto"
	"copperforge/internal/store"
)

// Deploying to nodes (issue #126 phase 5). A deployment goes to the
// project's prod or dev node: the node's agent downloads the commit's
// archive (a signed, deployment-bound request), unpacks it as the
// unprivileged coppersmith user into a fresh ~/apps/<dir>, and runs the
// fixed compose script as coppersmith with rootless Docker, on the compose
// files compiled from the project's container template (issue #143). Root
// only opens the public ports in the node's firewall. The script below
// interpolates no setting: it uses only COPPERFORGE_* values from validated
// numbers, names and hex, and names derived from the validated app
// directory; everything else comes from the compiled files.

// ErrNodeDisconnected is wrapped by a NodeRunner's Exec when the node's
// agent disconnected before the exec ended.
var ErrNodeDisconnected = errors.New("the node's agent disconnected")

// NodeRunner reaches nodes (the web package implements it over the hub).
type NodeRunner interface {
	// Node loads a node and reports whether its agent is connected.
	Node(ctx context.Context, id int64) (store.Node, bool, error)
	// Firewall opens the node's ports (its settings plus every project's
	// public port on it), when its firewall is on. Waiting on the node
	// (a setup running) is reported to out.
	Firewall(ctx context.Context, nodeID int64, out io.Writer) error
	// Exec runs an app exec as coppersmith and waits for it; output goes
	// to out as it comes.
	Exec(ctx context.Context, nodeID int64, req nodeproto.AppExec, out io.Writer) (nodeproto.AppExecDone, error)
	// OfferRelease makes a deployment's archive downloadable by its node
	// until release is called.
	OfferRelease(deploymentID, nodeID int64, data []byte) (rel nodeproto.Release, release func())
}

// NodeKind reports whether a deployment type can deploy to a node: the
// compose kind (issue #143) and the two Docker types it replaced, which
// deploy with the template compose.FromLegacy makes of them (the host-nginx
// and custom-command types need root or free-form commands, which nodes do
// not allow).
func NodeKind(kind string) bool {
	return kind == store.DeployCompose || kind == store.DeployStaticDocker || kind == store.DeployContainer
}

// NodeTimeout bounds a deployment's script on the node.
const NodeTimeout = 40 * 60 // seconds

// composePrelude checks the app directory, the environment and the
// compiled compose files, records the release, checks Docker and Compose,
// and defines dc (docker compose with the app's files, never reading .env
// for interpolation), stop_db and check_ports.
const composePrelude = `dir=$(basename "$PWD")
case "$dir" in
  ""|[!a-z0-9]*|*[!a-z0-9._-]*|*..*) echo "invalid app directory" >&2; exit 1 ;;
esac
env="${COPPERFORGE_ENV:-}"
case "$env" in
  prod|dev) ;;
  *) echo "invalid environment" >&2; exit 1 ;;
esac
proj="cf_$(printf '%s' "$dir" | tr . _)"
db="` + DBPrefix + `$dir"
printf '%s\n' "$COPPERFORGE_COMMIT" > ` + ReleaseFile + `
command -v docker >/dev/null 2>&1 && docker info >/dev/null 2>&1 || {
  echo "Rootless Docker does not answer for coppersmith on this node: turn Docker on in the node's Settings, or Re-run setup." >&2; exit 1; }
docker compose version >/dev/null 2>&1 || {
  echo "Docker Compose does not work for coppersmith on this node: Re-run setup on the node (it installs the compose plugin with Docker)." >&2; exit 1; }
for f in ` + compose.BaseFile + ` "` + compose.Dir + `/compose.$env.yaml"; do
  if [ ! -f "$f" ] || [ -L "$f" ]; then
    echo "$f is missing from the release: save the project's container template on its Docker tab (it commits the compose files), then deploy again." >&2
    exit 1
  fi
done
dc() { docker compose --env-file /dev/null -p "$proj" --project-directory . -f ` + compose.BaseFile + ` -f "` + compose.Dir + `/compose.$env.yaml" "$@"; }
# stop_db: the managed database is off. Its container and network go; the
# volume, password and dumps in ~/postgres/<dir> stay, so turning it back
# on resumes the same data.
stop_db() {
  if docker container inspect "$db" >/dev/null 2>&1; then
    docker rm -f "$db" >/dev/null
    echo "The managed database is off: stopped and removed the container $db (its volume $db, password and backups in ~/postgres/$dir are kept)"
  fi
  docker network rm "$db" >/dev/null 2>&1 || true
}
# check_ports runs before anything changes, so a busy public port fails
# the deployment with the running app untouched; this app's own
# containers (or the old deployment types' container) holding it are fine.
check_ports() {
  command -v ss >/dev/null 2>&1 || return 0
  for spec in $(printf '%s' "${COPPERFORGE_PORTS:-}" | tr , ' '); do
    port=${spec%/*}
    proto=${spec#*/}
    case "$port" in ""|*[!0-9]*) echo "invalid port $spec" >&2; exit 1 ;; esac
    if [ "$proto" = udp ]; then busy=$(ss -Hlun "sport = :$port" 2>/dev/null || true); else busy=$(ss -Hltn "sport = :$port" 2>/dev/null || true); fi
    [ -n "$busy" ] || continue
    [ -n "$(docker ps -q --filter "label=com.docker.compose.project=$proj" --filter "publish=$port" 2>/dev/null)" ] && continue
    [ -n "$(docker ps -q --filter "name=^copperforge-$dir\$" --filter "publish=$port" 2>/dev/null)" ] && continue
    [ -n "$(docker ps -q --filter "name=^copperforge-static-$dir\$" --filter "publish=$port" 2>/dev/null)" ] && continue
    echo "Port $port/$proto is already in use on this node by another program. If an app deployed before this server became a node still runs under root Docker, stop it (sudo docker rm -f <container>), then Re-run setup on the node so the root Docker daemon is turned off." >&2
    exit 1
  done
}
`

// NodeComposeCommand deploys the app with docker compose (issue #143): the
// files compiled from the project's container template (in the release,
// .copperforge/), as coppersmith with rootless Docker. It checks the files
// and the public ports (COPPERFORGE_PORTS, "port/proto" entries) before
// anything changes, pulls the images and builds the services, then
// replaces the old containers (and the old deployment types' container)
// with "up --remove-orphans". With COPPERFORGE_DB_MAJOR set (the managed
// database, issue #127) the database is checked before the build
// (db_check) and started after it (db_up), and the services that use it
// read ~/postgres/<dir>/app.env through COPPERFORGE_DB_ENV; without it, a
// database container left from before is stopped. Volumes are never
// removed. A .env in the release (placeEnv, issue #183) replaces the
// node's first.
var NodeComposeCommand = composePrelude + dbPrelude() + placeEnv + `if [ -n "$major" ]; then
  export ` + compose.DBEnvVar + `="$state/app.env"
fi
dc config -q
check_ports
if [ -n "$major" ]; then db_check; fi
dc pull --ignore-buildable --quiet || echo "Could not pull every image; using the copies on the node"
dc build
if [ -n "$major" ]; then db_up; fi
for c in "copperforge-$dir" "copperforge-static-$dir"; do
  if docker container inspect "$c" >/dev/null 2>&1; then
    docker rm -f "$c" >/dev/null
    echo "Removed $c, the container of the deployment type before container templates"
  fi
done
dc up -d --remove-orphans
if [ -z "$major" ]; then stop_db; fi
docker image prune -f --filter "label=copperforge.app=$dir" >/dev/null 2>&1 || true
dc ps
echo "Running the $env stack $proj from the container template"
if [ -n "$major" ]; then echo "Services that use the database reach PostgreSQL $major at ` + DBHost + `:5432 through DATABASE_URL and the PG* variables"; fi`

// NodeCommandFor is the script of a node deployment type ("" when the type
// cannot deploy to a node).
func NodeCommandFor(kind string) string {
	if NodeKind(kind) {
		return NodeComposeCommand
	}
	return ""
}

// NeedsReview reports whether a deployment gets the security review: every
// prod deployment, and dev deployments of merges an unattended run made.
// Dev deployments an administrator started (the button, or a merge they
// made) skip it. So do commits pulled from the remote by automatic sync
// (issue #141), prod included; Pipeline.review records why.
func NeedsReview(d store.Deployment) bool {
	if d.Trigger == store.TriggerPull {
		return false
	}
	return d.Env != store.EnvDev || d.Trigger == store.TriggerDevMerged || d.Trigger == store.TriggerDevAgent
}

// AppPath is an app directory's absolute path on a node.
func AppPath(dir string) string { return "/home/coppersmith/apps/" + dir }
