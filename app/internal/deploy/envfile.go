package deploy

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"copperforge/internal/compose"
	"copperforge/internal/dotenv"
	"copperforge/internal/nodeproto"
	"copperforge/internal/store"
)

// .env files (issue #183). The dev and prod .env of a project are saved in
// Copperforge. A deployment's release carries its environment's file, and
// ApplyEnv brings a change to the running app without a release. The
// contents only ever travel as a file in an archive the node downloads
// (never as an argument, an exec environment entry or part of a script).

// EnvStaged is where a release carries the app's .env.
const EnvStaged = compose.Dir + "/app.env"

// placeEnv moves a release's .env into place. Without one the node's own
// file, which the agent carried over, stays.
const placeEnv = `if [ -f ` + EnvStaged + ` ] && [ ! -L ` + EnvStaged + ` ]; then
  rm -rf .env
  mv ` + EnvStaged + ` .env
  chmod 600 .env
  echo "Placed the .env saved in Copperforge"
fi
`

// Limits on the .env scripts.
const (
	envApplyTimeout = 600  // seconds
	envReadTimeout  = 60   // seconds
	maxEnvOutput    = 1500 // characters of output shown when applying fails
)

// EnvApplyScript gives the running app a changed .env. It runs in a
// directory of its own (cfenv.<project>.<env>, unpacked from an archive
// holding only app.env); $1 is the app directory. The containers are
// recreated from the release that is already there, without a build. When
// that fails, the previous .env and containers come back.
var EnvApplyScript = `stage=$(basename "$PWD")
case "$stage" in cfenv.[0-9]*.prod|cfenv.[0-9]*.dev) ;; *) echo "invalid directory" >&2; exit 1 ;; esac
case "$stage" in *[!a-z0-9.]*) echo "invalid directory" >&2; exit 1 ;; esac
app=$1
case "$app" in
  ""|[!a-z0-9]*|*[!a-z0-9._-]*|*..*) echo "invalid app directory" >&2; exit 1 ;;
esac
trap 'rm -rf "$HOME/apps/$stage" "$HOME/apps/.$stage.old" "$HOME/apps/.$stage.new"' EXIT
if [ ! -f app.env ] || [ -L app.env ]; then echo "The new .env did not arrive" >&2; exit 1; fi
if [ ! -s "$HOME/apps/$app/` + ReleaseFile + `" ]; then
  echo "~/apps/$app holds no release on this node: deploy the app first" >&2; exit 1
fi
cd "$HOME/apps/$app"
COPPERFORGE_COMMIT=$(cat ` + ReleaseFile + `)
` + composePrelude + dbPrelude() + `uses_db=""
if grep -q '` + compose.DBEnvVar + `' ` + compose.BaseFile + `; then
  uses_db=1
  if [ ! -s "$state/password" ]; then echo "The managed database is not set up on this node: deploy the app first" >&2; exit 1; fi
  pw=$(tr -d '\n' < "$state/password")
  case "$pw" in *[!0-9a-f]*|"") echo "~/postgres/$dir/password is not valid" >&2; exit 1 ;; esac
  export ` + compose.DBEnvVar + `="$state/app.env"
fi
up() {
  if [ -n "$uses_db" ]; then db_env || return 1; fi
  dc config -q && dc up -d --no-build
}
old="$HOME/apps/$stage/old.env"
if [ -f .env ] && [ ! -L .env ]; then cp -p .env "$old"; fi
rm -rf .env
mv "$HOME/apps/$stage/app.env" .env
chmod 600 .env
if ! up; then
  echo "The containers did not start with the new .env: putting the previous one back" >&2
  rm -f .env
  if [ -f "$old" ]; then mv "$old" .env; fi
  up || echo "The previous containers did not start again either: redeploy the app" >&2
  exit 1
fi
dc ps
echo "The $env stack $proj runs with the new .env"`

// Exit codes of EnvReadScript.
const (
	envReadNone   = 3
	envReadNoFile = 4
	envReadBig    = 5
)

// EnvReadScript prints the .env of the app directory $1, base64 encoded.
var EnvReadScript = `case "$1" in
  ""|[!a-z0-9]*|*[!a-z0-9._-]*|*..*) echo "invalid app directory" >&2; exit 1 ;;
esac
f="$HOME/apps/$1/.env"
if [ ! -e "$f" ] && [ ! -L "$f" ]; then exit ` + strconv.Itoa(envReadNone) + `; fi
if [ ! -f "$f" ] || [ -L "$f" ]; then exit ` + strconv.Itoa(envReadNoFile) + `; fi
if [ "$(wc -c < "$f")" -gt ` + strconv.Itoa(dotenv.MaxSize) + ` ]; then exit ` + strconv.Itoa(envReadBig) + `; fi
base64 < "$f" | tr -d '\n'`

// ErrNoEnvFile means the node has no .env for the app.
var ErrNoEnvFile = errors.New("the node has no .env for this app")

// envTarget loads what reaching an environment's app needs.
func (p *Pipeline) envTarget(ctx context.Context, projectID int64, env string) (store.Project, store.DeployConfig, store.Node, error) {
	var node store.Node
	proj, err := p.Store.GetProject(ctx, projectID)
	if err != nil {
		return proj, store.DeployConfig{}, node, err
	}
	cfg, err := p.Store.GetDeployConfig(ctx, projectID)
	if err != nil {
		return proj, cfg, node, err
	}
	id := cfg.NodeFor(env)
	if id == 0 || cfg.Target != store.TargetNode {
		return proj, cfg, node, fmt.Errorf("no %s node is set", env)
	}
	node, connected, err := p.Nodes.Node(ctx, id)
	switch {
	case err != nil:
		return proj, cfg, node, err
	case node.Status != store.NodeActive:
		return proj, cfg, node, fmt.Errorf("node %s is not approved", node.Name)
	case node.Role != env:
		return proj, cfg, node, fmt.Errorf("node %s is not a %s node", node.Name, env)
	case !connected:
		return proj, cfg, node, fmt.Errorf("node %s's agent is not connected", node.Name)
	}
	return proj, cfg, node, nil
}

// ReadEnv reads the .env an environment's node has for the app
// (ErrNoEnvFile when there is none).
func (p *Pipeline) ReadEnv(ctx context.Context, projectID int64, env string) (string, error) {
	proj, cfg, node, err := p.envTarget(ctx, projectID, env)
	if err != nil {
		return "", err
	}
	done, err := p.Nodes.Exec(ctx, node.ID, nodeproto.AppExec{ID: envExecID("read", projectID, env), Script: EnvReadScript,
		Args: []string{store.AppDirName(cfg.DeployDir, proj.Name)}, Timeout: envReadTimeout, Capture: true}, &tailBuf{})
	switch {
	case err != nil:
		return "", err
	case done.Error != "":
		return "", errors.New(done.Error)
	case done.Exit == envReadNone:
		return "", ErrNoEnvFile
	case done.Exit == envReadNoFile:
		return "", errors.New("the .env on the node is not a regular file")
	case done.Exit == envReadBig:
		return "", fmt.Errorf("the .env on the node is larger than %d KiB", dotenv.MaxSize>>10)
	case done.Exit != 0:
		return "", fmt.Errorf("reading the .env on the node failed (exit %d)", done.Exit)
	}
	b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(done.Output))
	if err != nil {
		return "", errors.New("the node's reply could not be read")
	}
	return string(b), nil
}

// ApplyEnv recreates an environment's running containers with its saved
// .env. The caller holds the project's deployment lock; archiveID is an
// archive ID no deployment has. Its errors carry no secret.
func (p *Pipeline) ApplyEnv(ctx context.Context, projectID int64, env string, archiveID int64) error {
	if on, err := p.Store.DeploymentsEnabled(ctx); err != nil || !on {
		return errors.New("deployments are turned off in Settings")
	}
	f, err := p.Store.GetEnvFile(ctx, projectID, env)
	if err != nil {
		return fmt.Errorf("load the saved .env: %w", err)
	}
	proj, cfg, node, err := p.envTarget(ctx, projectID, env)
	switch {
	case err != nil:
		return err
	case !cfg.Enabled:
		return errors.New("deployments are turned off for this project")
	case cfg.Off(env):
		return errors.New("the " + env + " app is turned off; redeploying it brings the change")
	case cfg.Stopped(env):
		return errors.New("dev is stopped while it runs the same commit as prod; its next deployment brings the change")
	}
	sec, err := p.Store.DeploySecrets(ctx, projectID)
	if err != nil {
		return err
	}
	data, err := envArchive(f.Content)
	if err != nil {
		return err
	}
	rel, release := p.Nodes.OfferRelease(archiveID, node.ID, data)
	defer release()
	addrs, _ := AddressEnv(p.Store.EnvAddresses(ctx, projectID, env))
	out := &tailBuf{}
	done, err := p.Nodes.Exec(ctx, node.ID, nodeproto.AppExec{ID: envExecID("apply", projectID, env), Script: EnvApplyScript,
		Args: []string{store.AppDirName(cfg.DeployDir, proj.Name)}, Env: append([]string{"COPPERFORGE_ENV=" + env}, addrs...),
		Dir: EnvDir(projectID, env), Release: &rel, Timeout: envApplyTimeout}, out)
	switch {
	case errors.Is(err, ErrNodeDisconnected):
		return errors.New("the node's agent disconnected; the change may still be applied on the node. Apply it again")
	case err != nil:
		return errors.New(Scrub(err.Error(), sec.All()...))
	case done.Exit != 0 || done.Error != "":
		// Scrubbed before it is cut, so no part of a secret survives.
		text := []rune(Scrub(out.String(), sec.All()...))
		if len(text) > maxEnvOutput {
			text = text[len(text)-maxEnvOutput:]
		}
		return fmt.Errorf("the node could not apply it (exit %d)%s\n%s", done.Exit, errSuffix(Scrub(done.Error, sec.All()...)), string(text))
	}
	if err := p.Store.MarkEnvApplied(context.WithoutCancel(ctx), projectID, env, f.Version, node.ID); err != nil {
		return err
	}
	if u := cfg.HealthFor(env); u != "" {
		if err := p.health(ctx, u, func(string, ...any) {}); err != nil {
			return errors.New("the app runs with the new .env, but its health check fails: " + Scrub(err.Error(), sec.All()...))
		}
	}
	return nil
}

// EnvDir is the directory a changed .env is unpacked into on the node.
func EnvDir(projectID int64, env string) string {
	return store.EnvDirPrefix + strconv.FormatInt(projectID, 10) + "." + env
}

func envExecID(what string, projectID int64, env string) string {
	return "env-" + what + "-" + strconv.FormatInt(projectID, 10) + "-" + env + "-" + strconv.FormatInt(time.Now().UnixNano(), 36)
}

// envArchive is the gzipped tar EnvApplyScript runs in.
func envArchive(content string) ([]byte, error) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	err := tw.WriteHeader(&tar.Header{Name: "app.env", Typeflag: tar.TypeReg, Mode: 0o600, Size: int64(len(content)), ModTime: time.Now(), Format: tar.FormatPAX})
	if err == nil {
		_, err = tw.Write([]byte(content))
	}
	err = errors.Join(err, tw.Close(), gz.Close())
	return buf.Bytes(), err
}

// tailBuf keeps the end of an exec's output.
type tailBuf struct {
	mu sync.Mutex
	b  []byte
}

func (t *tailBuf) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.b = append(t.b, p...)
	if len(t.b) > 512<<10 {
		t.b = append([]byte(nil), t.b[len(t.b)-256<<10:]...)
	}
	return len(p), nil
}

func (t *tailBuf) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.TrimSpace(strings.ToValidUTF8(string(t.b), ""))
}
