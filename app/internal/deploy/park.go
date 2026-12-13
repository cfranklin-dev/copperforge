package deploy

import "copperforge/internal/nodeproto"

// Stopping an app: parking dev once prod runs the same commit (issue #162),
// and turning prod or dev off and on (issue #194). AppStopScript runs as coppersmith through an app
// exec in the app's directory. Like the deploy script it interpolates
// nothing (the directory comes from the validated deploy dir and is checked
// again), it only stops the containers of the app's compose project (no
// rm, no down, no volume is touched; the managed database, private and
// backed up nightly, keeps running), and a stack that is not running is
// not an error. A deployment's "up", or AppStartScript, starts the
// containers again.
const AppStopScript = `dir=$(basename "$PWD")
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
# "always" would start the app again when Docker or the node restarts.
for id in $ids; do
  if [ "$(docker inspect -f '{{.HostConfig.RestartPolicy.Name}}' "$id")" = always ]; then
    docker update --restart unless-stopped "$id" >/dev/null
  fi
done
docker stop $ids >/dev/null
echo "Stopped the stack $proj (containers and volumes are kept)"`

// AppStopExec is the app exec that stops the app in dir.
func AppStopExec(id, dir string) nodeproto.AppExec {
	return nodeproto.AppExec{ID: id, Script: AppStopScript, Dir: dir, Timeout: 300, Capture: true}
}

// AppStartScript starts the stopped containers of the app's compose project
// again, as they were, the oldest first (compose creates dependencies before
// what needs them). Like AppStopScript it interpolates nothing. An app
// without containers is an error: it needs a deployment.
const AppStartScript = `dir=$(basename "$PWD")
case "$dir" in
  ""|[!a-z0-9]*|*[!a-z0-9._-]*|*..*) echo "invalid app directory" >&2; exit 1 ;;
esac
proj="cf_$(printf '%s' "$dir" | tr . _)"
command -v docker >/dev/null 2>&1 && docker info >/dev/null 2>&1 || {
  echo "Rootless Docker does not answer for coppersmith on this node" >&2; exit 1; }
ids=$(docker ps -aq --filter "label=com.docker.compose.project=$proj" | tac)
if [ -z "$ids" ]; then
  echo "Nothing of $proj is on this node any more: redeploy it" >&2
  exit 1
fi
docker start $ids >/dev/null
echo "Started the stack $proj"`

// AppStartExec is the app exec that starts the stopped app in dir.
func AppStartExec(id, dir string) nodeproto.AppExec {
	return nodeproto.AppExec{ID: id, Script: AppStartScript, Dir: dir, Timeout: 300, Capture: true}
}
