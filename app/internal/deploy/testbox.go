package deploy

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"path"
	"regexp"
	"strconv"
	"strings"

	"copperforge/internal/compose"
	"copperforge/internal/nodeproto"
	"copperforge/internal/store"
)

// Test containers (issue #165): an agent step with dev node tools, in a
// project that opted in, may run free-form shell commands, but only inside
// a throwaway container on the project's dev node, in the coppersmith
// user's rootless Docker. The scripts below are fixed: the command reaches
// the node as a file of the step's release archive and is only ever run
// by the container's shell, never by a shell on the node. The container
// gets the run's files copied in (no bind mount, no volume, no .env, no
// published port, none of the app's networks) and a network of its own
// whose traffic to private, loopback and link-local addresses is
// rejected by rules in rootless Docker's network namespace; when those
// rules cannot be set, nothing starts. It lives for one step (TestStop),
// and at most TestLifetime.

// Test container limits.
const (
	TestTimeout     = 600   // seconds a command may run by default
	TestMaxTimeout  = 1800  // seconds a command may run at most
	TestLifetime    = 14400 // seconds a test container lives at most
	TestMaxImages   = 10    // images offered from the container template
	TestMaxCommand  = 64 << 10
	TestMemory      = "2g"
	TestPids        = "1024"
	TestOutputLimit = 16000 // characters of output returned to the agent
	// TestDirPrefix starts a test directory's name under ~/apps; deploy
	// directories may not use it (ReservedAppDir).
	TestDirPrefix = store.TestDirPrefix
	// TestOutputMarker separates the setup output from the command's.
	TestOutputMarker = "@@copperforge-test-command@@"
	// TestExitMarker precedes the command's exit status.
	TestExitMarker = "@@copperforge-test-exit "
	// TestTimeoutMarker says the command ran out of time.
	TestTimeoutMarker = "@@copperforge-test-timeout@@"
)

// ReservedAppDir reports whether an app directory name belongs to test
// containers or .env changes, so a deployment may not use it.
func ReservedAppDir(dir string) bool { return store.ReservedAppDir(dir) }

// TestBlockedNets are the destinations a test container cannot reach:
// private, carrier-grade NAT, loopback, link-local, "this network",
// multicast and reserved IPv4 ranges (the LAN, the node itself through
// rootless Docker's gateway, the node's other containers and cloud
// metadata services). The test network has no IPv6.
var TestBlockedNets = []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "100.64.0.0/10",
	"127.0.0.0/8", "169.254.0.0/16", "0.0.0.0/8", "224.0.0.0/4", "240.0.0.0/4"}

// testPrelude checks the names (positional parameters, validated again
// here) and Docker, and defines inns (a command in rootless Docker's
// network and mount namespaces, where its iptables rules live), isolate
// (the reject rules for the test bridge, checked, with DNS to the
// namespace's resolver let through) and unisolate.
var testPrelude = `name=$1; br=$2
case "$name" in cftest-r[0-9]*-s[0-9]*) ;; *) echo "invalid test container name" >&2; exit 1 ;; esac
case "$name" in *[!a-z0-9-]*) echo "invalid test container name" >&2; exit 1 ;; esac
case "$br" in cft[0-9a-f]*) ;; *) echo "invalid test bridge name" >&2; exit 1 ;; esac
case "$br" in *[!a-z0-9]*) echo "invalid test bridge name" >&2; exit 1 ;; esac
PATH="$PATH:/usr/sbin:/sbin"
command -v docker >/dev/null 2>&1 && docker info >/dev/null 2>&1 || {
  echo "Rootless Docker does not answer for coppersmith on this node: turn Docker on in the node's Settings, or Re-run setup." >&2; exit 1; }
nets="` + strings.Join(TestBlockedNets, " ") + `"
inns() {
  pid=$(cat "$XDG_RUNTIME_DIR/docker.pid" 2>/dev/null) || return 1
  case "$pid" in ""|*[!0-9]*) return 1 ;; esac
  nsenter -U --preserve-credentials -n -m -t "$pid" "$@"
}
# dns: the IPv4 nameservers of rootless Docker's namespace (RootlessKit's
# 10.0.2.3, normally). Docker's embedded DNS forwards a container's lookups
# from the container's own namespace, so they cross the test bridge and
# need an ACCEPT above the REJECTs, on port 53 only.
dns() { inns cat /etc/resolv.conf 2>/dev/null | awk '$1 == "nameserver" && $2 ~ /^[0-9]+[.][0-9]+[.][0-9]+[.][0-9]+$/ { print $2 }'; }
undns() {
  for d in $1; do for p in udp tcp; do
    while inns iptables -D DOCKER-USER -i "$br" -d "$d" -p "$p" --dport 53 -j ACCEPT 2>/dev/null; do :; done
  done; done
}
isolate() {
  for n in $nets; do
    inns iptables -C DOCKER-USER -i "$br" -d "$n" -j REJECT 2>/dev/null ||
      inns iptables -I DOCKER-USER -i "$br" -d "$n" -j REJECT || return 1
    inns iptables -C DOCKER-USER -i "$br" -d "$n" -j REJECT || return 1
  done
  ns=$(dns) || true
  undns "$ns"
  for d in $ns; do for p in udp tcp; do
    inns iptables -I DOCKER-USER -i "$br" -d "$d" -p "$p" --dport 53 -j ACCEPT || return 1
  done; done
}
unisolate() {
  undns "$(dns)"
  for n in $nets; do
    while inns iptables -D DOCKER-USER -i "$br" -d "$n" -j REJECT 2>/dev/null; do :; done
  done
}
`

// TestRunScript runs one command in the step's test container. It runs in
// the step's test directory (~/apps/cftest.r<run>.s<step>, unpacked from
// the call's release: the run's files in workspace/, the paths the run
// deleted in deleted, the command in command.sh). Parameters: container
// name, bridge name, image, timeout in seconds. Old test directories and
// networks (past TestLifetime) are swept first. The container is created
// on the first call (its own network, isolated before it starts) and kept
// for the step; every call re-checks the isolation, copies the files in
// and runs the command with sh in /workspace.
var TestRunScript = testPrelude + `image=$3; limit=$4
dir=$(basename "$PWD")
case "$dir" in cftest.r[0-9]*.s[0-9]*) ;; *) echo "invalid test directory" >&2; exit 1 ;; esac
case "$dir" in *[!a-z0-9.]*) echo "invalid test directory" >&2; exit 1 ;; esac
case "$limit" in ""|*[!0-9]*) echo "invalid timeout" >&2; exit 1 ;; esac
case "$image" in ""|-*) echo "invalid image" >&2; exit 1 ;; esac
for f in workspace command.sh deleted; do
  if [ ! -e "$f" ] || [ -L "$f" ]; then echo "$f is missing from the test files" >&2; exit 1; fi
done
find "$HOME/apps" -maxdepth 1 \( -name 'cftest.*' -o -name '.cftest.*' \) ! -name "$dir" -mmin +` + strconv.Itoa(TestLifetime/60+10) + ` -exec rm -rf {} + 2>/dev/null || true
docker network prune -f --filter label=copperforge.test=1 --filter until=` + strconv.Itoa(TestLifetime/3600+1) + `h >/dev/null 2>&1 || true
if [ -z "$(docker ps -q --filter "name=^$name\$")" ]; then
  docker rm -f "$name" >/dev/null 2>&1 || true
  if ! docker network inspect "$name" >/dev/null 2>&1; then
    docker network create --label copperforge.test=1 -o com.docker.network.bridge.name="$br" "$name" >/dev/null
  fi
fi
if ! isolate; then
  docker rm -f "$name" >/dev/null 2>&1 || true
  docker network rm "$name" >/dev/null 2>&1 || true
  echo "Could not keep the test network away from private addresses (iptables in rootless Docker's network namespace, through nsenter): no test container was started." >&2
  exit 1
fi
if [ -z "$(docker ps -q --filter "name=^$name\$")" ]; then
  echo "Starting a test container from $image (memory ` + TestMemory + `, at most ` + TestPids + ` processes)"
  docker run -d --rm --name "$name" --label copperforge.test=1 --network "$name" \
    --memory ` + TestMemory + ` --memory-swap ` + TestMemory + ` --pids-limit ` + TestPids + ` \
    --cap-drop NET_RAW --cap-drop MKNOD --security-opt no-new-privileges \
    -w /workspace --entrypoint sleep "$image" ` + strconv.Itoa(TestLifetime) + ` >/dev/null || {
    echo "The test container did not start from $image. Its image needs a sleep command and a shell (sh): pick another image (a build stage rather than a distroless or scratch one)." >&2
    docker network rm "$name" >/dev/null 2>&1 || true
    exit 1; }
fi
if [ -s deleted ]; then
  docker exec -i "$name" sh -c 'while IFS= read -r p; do [ -n "$p" ] && rm -rf -- "/workspace/$p"; done' < deleted
fi
docker exec "$name" mkdir -p /workspace
docker cp workspace/. "$name:/workspace"
docker cp command.sh "$name:/tmp/.copperforge-command.sh"
echo "` + TestOutputMarker + `"
start=$(date +%s)
set +e
timeout -k 10 "$limit" docker exec -w /workspace "$name" sh /tmp/.copperforge-command.sh < /dev/null 2>&1
rc=$?
set -e
if [ $(( $(date +%s) - start )) -ge "$limit" ]; then
  docker exec "$name" sh -c 'kill -9 -1' >/dev/null 2>&1 || true
  echo "` + TestTimeoutMarker + `"
fi
echo "` + TestExitMarker + `$rc@@"`

// TestStopScript removes a step's test container, its network and reject
// rules, and its test directory. Parameters: container name, bridge name,
// test directory.
var TestStopScript = testPrelude + `dir=$3
case "$dir" in cftest.r[0-9]*.s[0-9]*) ;; *) echo "invalid test directory" >&2; exit 1 ;; esac
case "$dir" in *[!a-z0-9.]*) echo "invalid test directory" >&2; exit 1 ;; esac
docker rm -f "$name" >/dev/null 2>&1 || true
unisolate
docker network rm "$name" >/dev/null 2>&1 || true
rm -rf "$HOME/apps/$dir" "$HOME/apps/.$dir.old" "$HOME/apps/.$dir.new"
echo "Removed the test container $name"`

// TestNames are a step's test directory, container and bridge names.
func TestNames(runID, stepID int64) (dir, container, bridge string) {
	r, s := strconv.FormatInt(runID, 10), strconv.FormatInt(stepID, 10)
	container = "cftest-r" + r + "-s" + s
	sum := sha256.Sum256([]byte(container))
	return TestDirPrefix + "r" + r + ".s" + s, container, "cft" + hex.EncodeToString(sum[:])[:12]
}

// TestRunExec is the app exec of one test command; rel is the release with
// the step's files and command (TestArchive's layout).
func TestRunExec(id string, runID, stepID int64, image string, timeout int, rel nodeproto.Release) nodeproto.AppExec {
	dir, name, br := TestNames(runID, stepID)
	return nodeproto.AppExec{ID: id, Script: TestRunScript, Args: []string{name, br, image, strconv.Itoa(timeout)},
		Dir: dir, Release: &rel, Timeout: timeout + 900, Capture: true}
}

// TestStopExec is the app exec that removes a step's test container.
func TestStopExec(id string, runID, stepID int64) nodeproto.AppExec {
	dir, name, br := TestNames(runID, stepID)
	return nodeproto.AppExec{ID: id, Script: TestStopScript, Args: []string{name, br, dir}, Timeout: 300, Capture: true}
}

// testImageRe is an image reference a test container may start from (a
// subset of what compose and the exec arguments accept).
var testImageRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._/-]{0,200}(:[A-Za-z0-9_][A-Za-z0-9_.-]{0,127})?(@sha256:[a-f0-9]{64})?$`)

// ValidTestImage reports whether an image may start a test container.
func ValidTestImage(image string) bool {
	return testImageRe.MatchString(image) && !strings.Contains(image, "..")
}

// TestImages lists the images a project's test containers may start from:
// each service's published image and the base images of each built
// service's Dockerfile (its FROM lines, without scratch, earlier stages
// and references built from ARGs), in template order, at most
// TestMaxImages. read returns a repository file (of the merged default
// branch, so a run cannot pick its own images).
func TestImages(t *compose.Template, read func(name string) ([]byte, error)) []string {
	if t == nil {
		return nil
	}
	var out []string
	seen := map[string]bool{}
	add := func(img string) {
		if len(out) < TestMaxImages && ValidTestImage(img) && !seen[img] {
			seen[img] = true
			out = append(out, img)
		}
	}
	for _, sv := range t.Services {
		switch sv.Source {
		case compose.SourceImage:
			add(sv.Image)
		case compose.SourceBuild:
			df := sv.Dockerfile
			if df == "" {
				df = "Dockerfile"
			}
			ctx := sv.Context
			if ctx == "" {
				ctx = "."
			}
			b, err := read(path.Clean(path.Join(ctx, df)))
			if err != nil {
				continue
			}
			for _, img := range DockerfileBases(b) {
				add(img)
			}
		}
	}
	return out
}

// DockerfileBases returns the base images of a Dockerfile's stages.
func DockerfileBases(b []byte) []string {
	var out []string
	stages := map[string]bool{}
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) < 2 || !strings.EqualFold(f[0], "FROM") {
			continue
		}
		f = f[1:]
		for len(f) > 0 && strings.HasPrefix(f[0], "--") {
			f = f[1:]
		}
		if len(f) == 0 {
			continue
		}
		img := f[0]
		if !strings.Contains(img, "$") && !strings.EqualFold(img, "scratch") && !stages[strings.ToLower(img)] {
			out = append(out, img)
		}
		if len(f) >= 3 && strings.EqualFold(f[1], "AS") {
			stages[strings.ToLower(f[2])] = true
		}
	}
	return out
}
