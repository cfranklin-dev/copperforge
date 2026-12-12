package deploy

import "copperforge/internal/nodeproto"

// Parking dev (issue #162): once prod runs the same commit as dev, the dev
// node's copy is stopped. DevStopScript runs as coppersmith through an app
// exec in the app's directory. Like the deploy script it interpolates
// nothing (the directory comes from the validated deploy dir and is checked
// again), it only stops the containers of the app's compose project (no
// rm, no down, no volume is touched; the managed database, private and
// backed up nightly, keeps running), and a stack that is not running is
// not an error. The next dev deployment's "up" starts the containers
// again.
const DevStopScript = `dir=$(basename "$PWD")
case "$dir" in
  ""|[!a-z0-9]*|*[!a-z0-9._-]*|*..*) echo "invalid app directory" >&2; exit 1 ;;
esac
proj="cf_$(printf '%s' "$dir" | tr . _)"
command -v docker >/dev/null 2>&1 && docker info >/dev/null 2>&1 || {
  echo "Rootless Docker does not answer for coppersmith on this node" >&2; exit 1; }
ids=$(docker ps -q --filter "label=com.docker.compose.project=$proj")
if [ -z "$ids" ]; then
  echo "Nothing of $proj is running"
  exit 0
fi
docker stop $ids >/dev/null
echo "Stopped the dev stack $proj (containers and volumes are kept; the next dev deployment starts it again)"`

// DevStopExec is the app exec that stops the dev copy of the app in dir.
func DevStopExec(id, dir string) nodeproto.AppExec {
	return nodeproto.AppExec{ID: id, Script: DevStopScript, Dir: dir, Timeout: 300, Capture: true}
}
