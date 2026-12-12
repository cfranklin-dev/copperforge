package sandbox

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Docker is the runner's backend: it drives the Docker Engine API (plain
// HTTP over the daemon's socket; no docker CLI, no SDK). Every container it
// creates carries the label LabelSandbox=<Instance>, and every operation on
// an ID checks that label first, so the runner can never act on a container
// it did not create (Copperforge's own, for one).
type Docker struct {
	opts DockerOptions
	http *http.Client
	base string

	mu    sync.Mutex
	users map[string][2]int // container ID -> uid, gid of its default user

	publishMu sync.Mutex // serialises host port choice and creation
	tunnelMu  sync.Mutex // serialises tunnel replacement (issue #109)
}

// DockerOptions configures the Docker backend.
type DockerOptions struct {
	Host     string  // unix:///var/run/docker.sock (default) or tcp://host:port
	Network  string  // the network sandboxes join; the runner must be on it to proxy
	Instance string  // label value that marks this runner's sandboxes
	CPUs     float64 // per sandbox
	MemoryMB int64   // per sandbox (no swap on top)
	Pids     int64   // processes per sandbox
	// Publishing dev server ports on the host (issue #101): host ports
	// PublishFrom..PublishTo (0 = never publish) bound to PublishAddr.
	PublishAddr string
	PublishFrom int
	PublishTo   int
	// TunnelImage is the cloudflared image tunnels run (issue #109), pinned
	// by digest or exact version; "" = tunnels are off.
	TunnelImage string
	// BuildImage is the Go image coppersmith agent builds run in (issue
	// #126); "" = DefaultBuildImage.
	BuildImage string
}

// DefaultTunnelImage is cloudflared 2026.10.2 (multi-arch index digest),
// the image tunnels run unless AGENTFLOW_RUNNER_TUNNEL_IMAGE overrides it.
const DefaultTunnelImage = "cloudflare/cloudflared@sha256:0e56c13c7058fcef9c4f0e7d83372f82330548dbf8f8b366f3d8b506526d93b2"

// Fixed limits of a tunnel container (issue #109).
const (
	tunnelMemoryMB = 256
	tunnelCPUs     = 0.5
	tunnelPids     = 256
	// tunnelMetrics is where cloudflared's metrics server listens: on the
	// dev sandbox's loopback only (the namespace is shared), never on the
	// sandbox network.
	tunnelMetrics = "127.0.0.1:20241"
)

// Labels on sandbox containers.
const (
	LabelSandbox = "copperforge.sandbox" // value: the runner instance
	labelKind    = "copperforge.kind"
	labelOwner   = "copperforge.owner"
	labelProject = "copperforge.project"
	labelPort    = "copperforge.port"
	labelHost    = "copperforge.host_port" // published host port (issue #101)
	labelParent  = "copperforge.parent"    // a tunnel's dev sandbox ID (issue #109)
)

// kindTunnel marks a dev sandbox's cloudflared container (issue #109). It
// is not a sandbox: List leaves it out, it takes no slot, and the sandbox
// operations (exec, upload, proxy, remove) refuse it.
const kindTunnel = "tunnel"

// apiVersion is the Engine API version requested: Docker 25 and later
// (and Podman's compatible API) accept it.
const apiVersion = "v1.44"

// Files the runner keeps inside a sandbox.
const (
	devPidFile = "/tmp/.copperforge-dev.pid"
	devLogFile = "/tmp/.copperforge-dev.log"
)

// keepAlive is the sandbox's main process; commands run beside it with exec.
var keepAlive = []string{"sh", "-c", "while :; do sleep 3600; done"}

// capabilities a sandbox keeps: enough for package managers that switch
// users or fix file ownership, nothing that reaches the host (no NET_RAW,
// MKNOD, SYS_CHROOT, SETFCAP, SETPCAP or AUDIT_WRITE).
var capabilities = []string{"CHOWN", "DAC_OVERRIDE", "FOWNER", "FSETID", "KILL", "SETGID", "SETUID", "NET_BIND_SERVICE"}

// NewDocker returns a Docker backend.
func NewDocker(opts DockerOptions) (*Docker, error) {
	if opts.Host == "" {
		opts.Host = "unix:///var/run/docker.sock"
	}
	t := &http.Transport{MaxIdleConns: 8, IdleConnTimeout: 90 * time.Second}
	base := "http://docker/" + apiVersion
	switch {
	case strings.HasPrefix(opts.Host, "unix://"):
		sock := strings.TrimPrefix(opts.Host, "unix://")
		t.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{Timeout: 10 * time.Second}).DialContext(ctx, "unix", sock)
		}
	case strings.HasPrefix(opts.Host, "tcp://"):
		base = "http://" + strings.TrimPrefix(opts.Host, "tcp://") + "/" + apiVersion
	default:
		return nil, fmt.Errorf("docker host %q must start with unix:// or tcp://", opts.Host)
	}
	if opts.Network == "" || opts.Instance == "" {
		return nil, errors.New("docker backend needs a network and an instance name")
	}
	return &Docker{opts: opts, http: &http.Client{Transport: t}, base: base, users: map[string][2]int{}}, nil
}

func (d *Docker) request(ctx context.Context, method, p string, q url.Values, body any) (*http.Response, error) {
	var r io.Reader
	ctype := ""
	switch b := body.(type) {
	case nil:
	case io.Reader:
		r, ctype = b, "application/x-tar"
	default:
		buf, err := json.Marshal(b)
		if err != nil {
			return nil, err
		}
		r, ctype = bytes.NewReader(buf), "application/json"
	}
	u := d.base + p
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, r)
	if err != nil {
		return nil, err
	}
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	resp, err := d.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("docker: %w", scrub(err))
	}
	return resp, nil
}

// call sends a request and decodes a JSON reply into out (nil = discard).
func (d *Docker) call(ctx context.Context, method, p string, q url.Values, body, out any) error {
	resp, err := d.request(ctx, method, p, q, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return dockerError(resp)
	}
	if out == nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		return nil
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(out)
}

type dockerErr struct {
	status int
	msg    string
}

func (e *dockerErr) Error() string { return "docker: " + e.msg }

func dockerError(resp *http.Response) error {
	var m struct {
		Message string `json:"message"`
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if json.Unmarshal(b, &m) != nil || m.Message == "" {
		m.Message = strings.TrimSpace(string(b))
	}
	if m.Message == "" {
		m.Message = resp.Status
	}
	return &dockerErr{status: resp.StatusCode, msg: m.Message}
}

func isStatus(err error, code int) bool {
	var de *dockerErr
	return errors.As(err, &de) && de.status == code
}

// Ping checks that the daemon answers and the sandbox network exists.
func (d *Docker) Ping(ctx context.Context) error {
	if err := d.call(ctx, http.MethodGet, "/_ping", nil, nil, nil); err != nil {
		return err
	}
	if err := d.call(ctx, http.MethodGet, "/networks/"+url.PathEscape(d.opts.Network), nil, nil, nil); err != nil {
		if isStatus(err, http.StatusNotFound) {
			return fmt.Errorf("the sandbox network %q does not exist (the compose file creates it)", d.opts.Network)
		}
		return err
	}
	return nil
}

type container struct {
	ID      string `json:"Id"`
	Created string `json:"Created"`
	Config  struct {
		Image  string            `json:"Image"`
		Labels map[string]string `json:"Labels"`
	} `json:"Config"`
	State struct {
		Running   bool   `json:"Running"`
		ExitCode  int    `json:"ExitCode"`
		StartedAt string `json:"StartedAt"`
	} `json:"State"`
	NetworkSettings struct {
		Networks map[string]struct {
			IPAddress string `json:"IPAddress"`
		} `json:"Networks"`
	} `json:"NetworkSettings"`
}

// inspect returns a sandbox container, or ErrNotFound when the ID is not
// one of this runner's sandboxes. A tunnel container is not a sandbox.
func (d *Docker) inspect(ctx context.Context, id string) (container, error) {
	c, err := d.inspectAny(ctx, id)
	if err == nil && c.Config.Labels[labelKind] == kindTunnel {
		return container{}, ErrNotFound
	}
	return c, err
}

// inspectAny returns any container of this runner's, tunnels included.
func (d *Docker) inspectAny(ctx context.Context, id string) (container, error) {
	var c container
	if id == "" || strings.ContainsAny(id, "/?#%") {
		return c, ErrNotFound
	}
	err := d.call(ctx, http.MethodGet, "/containers/"+url.PathEscape(id)+"/json", nil, nil, &c)
	if isStatus(err, http.StatusNotFound) {
		return c, ErrNotFound
	}
	if err != nil {
		return c, err
	}
	if c.Config.Labels[LabelSandbox] != d.opts.Instance {
		return c, ErrNotFound
	}
	return c, nil
}

func (d *Docker) infoOf(id, image string, labels map[string]string, created time.Time) Info {
	project, _ := strconv.ParseInt(labels[labelProject], 10, 64)
	port, _ := strconv.Atoi(labels[labelPort])
	info := Info{ID: id, Kind: labels[labelKind], Owner: labels[labelOwner], Project: project, Image: image, Port: port, Created: created}
	if hp, _ := strconv.Atoi(labels[labelHost]); hp > 0 {
		info.HostAddr, info.HostPort = d.opts.PublishAddr, hp
	}
	return info
}

// List returns this runner's sandboxes.
func (d *Docker) List(ctx context.Context) ([]Info, error) {
	filters, _ := json.Marshal(map[string][]string{"label": {LabelSandbox + "=" + d.opts.Instance}})
	var list []struct {
		ID      string            `json:"Id"`
		Image   string            `json:"Image"`
		Created int64             `json:"Created"`
		State   string            `json:"State"`
		Labels  map[string]string `json:"Labels"`
	}
	if err := d.call(ctx, http.MethodGet, "/containers/json", url.Values{"all": {"true"}, "filters": {string(filters)}}, nil, &list); err != nil {
		return nil, err
	}
	out := make([]Info, 0, len(list))
	for _, c := range list {
		if c.Labels[LabelSandbox] != d.opts.Instance || c.Labels[labelKind] == kindTunnel {
			continue
		}
		info := d.infoOf(c.ID, c.Image, c.Labels, time.Unix(c.Created, 0).UTC())
		info.Running = c.State == "running"
		out = append(out, info)
	}
	return out, nil
}

// pullRef is an image reference with an explicit tag, so a pull never
// fetches every tag of a repository.
func pullRef(image string) string {
	if strings.Contains(image, "@") {
		return image
	}
	last := image[strings.LastIndex(image, "/")+1:]
	if strings.Contains(last, ":") {
		return image
	}
	return image + ":latest"
}

func (d *Docker) ensureImage(ctx context.Context, image string) error {
	err := d.call(ctx, http.MethodGet, "/images/"+url.PathEscape(image)+"/json", nil, nil, nil)
	if err == nil || !isStatus(err, http.StatusNotFound) {
		return err
	}
	resp, err := d.request(ctx, http.MethodPost, "/images/create", url.Values{"fromImage": {pullRef(image)}}, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("pull %s: %w", image, dockerError(resp))
	}
	// Progress is streamed as JSON lines; a failure arrives as an error line.
	dec := json.NewDecoder(resp.Body)
	for {
		var m struct {
			Error string `json:"error"`
		}
		if err := dec.Decode(&m); err == io.EOF {
			return nil
		} else if err != nil {
			return fmt.Errorf("pull %s: %w", image, err)
		}
		if m.Error != "" {
			return fmt.Errorf("pull %s: %s", image, m.Error)
		}
	}
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// Create pulls the image when needed and starts a sandbox container with
// the runner's fixed limits. Nothing from the host is mounted.
func (d *Docker) Create(ctx context.Context, spec Spec) (Info, error) {
	if spec.Publish && d.opts.PublishFrom <= 0 {
		return Info{}, ErrPublishDisabled
	}
	if err := d.ensureImage(ctx, spec.Image); err != nil {
		return Info{}, err
	}
	labels := map[string]string{
		LabelSandbox: d.opts.Instance,
		labelKind:    spec.Kind,
		labelOwner:   spec.Owner,
		labelProject: strconv.FormatInt(spec.Project, 10),
		labelPort:    strconv.Itoa(spec.Port),
	}
	name := "copperforge-" + spec.Owner + "-" + randomHex(3)
	var created struct {
		ID string `json:"Id"`
	}
	hostPort := 0
	if spec.Publish {
		// Issue #101: publish the dev port on the host. The port is chosen
		// here from the configured range, never by the caller.
		d.publishMu.Lock()
		defer d.publishMu.Unlock()
		var err error
		if hostPort, err = d.freeHostPort(ctx); err != nil {
			return Info{}, err
		}
		labels[labelHost] = strconv.Itoa(hostPort)
	}
	body := d.containerBody(spec, labels, hostPort)
	if err := d.call(ctx, http.MethodPost, "/containers/create", url.Values{"name": {name}}, body, &created); err != nil {
		return Info{}, err
	}
	cleanup := func(err error) (Info, error) {
		_ = d.Remove(context.WithoutCancel(ctx), created.ID)
		return Info{}, err
	}
	if err := d.call(ctx, http.MethodPost, "/containers/"+created.ID+"/start", nil, nil, nil); err != nil {
		return cleanup(err)
	}
	uid, gid, err := d.detectUser(ctx, created.ID)
	if err != nil {
		return cleanup(fmt.Errorf("the image cannot run sh (it needs a POSIX shell): %w", err))
	}
	d.mu.Lock()
	d.users[created.ID] = [2]int{uid, gid}
	d.mu.Unlock()
	// Create the workspace owned by the image's user.
	if err := d.Upload(ctx, created.ID, emptyTar()); err != nil {
		return cleanup(fmt.Errorf("create the workspace: %w", err))
	}
	info := d.infoOf(created.ID, spec.Image, labels, time.Now().UTC())
	info.Running = true
	return info, nil
}

// containerBody is the Engine API create request for a sandbox: the
// runner's fixed limits, nothing from the host mounted, and the dev port
// published on PublishAddr:hostPort when hostPort > 0.
func (d *Docker) containerBody(spec Spec, labels map[string]string, hostPort int) map[string]any {
	env := append([]string{"CI=true"}, spec.Env...)
	mem := d.opts.MemoryMB << 20
	hc := map[string]any{
		"Init":           true,
		"NetworkMode":    d.opts.Network,
		"Memory":         mem,
		"MemorySwap":     mem,
		"NanoCpus":       int64(d.opts.CPUs * 1e9),
		"PidsLimit":      d.opts.Pids,
		"CapDrop":        []string{"ALL"},
		"CapAdd":         capabilities,
		"SecurityOpt":    []string{"no-new-privileges"},
		"Privileged":     false,
		"ReadonlyRootfs": false,
		"LogConfig":      map[string]any{"Type": "none"},
		"RestartPolicy":  map[string]any{"Name": "no"},
	}
	body := map[string]any{
		"Image":      spec.Image,
		"Entrypoint": []string{},
		"Cmd":        keepAlive,
		"Env":        env,
		"Labels":     labels,
		"HostConfig": hc,
	}
	if hostPort > 0 {
		key := strconv.Itoa(spec.Port) + "/tcp"
		body["ExposedPorts"] = map[string]any{key: map[string]any{}}
		hc["PortBindings"] = map[string]any{
			key: []map[string]string{{"HostIp": d.opts.PublishAddr, "HostPort": strconv.Itoa(hostPort)}},
		}
	}
	return body
}

// freeHostPort returns the first port of the publish range that none of
// this runner's sandboxes has published (issue #101). The caller holds
// publishMu.
func (d *Docker) freeHostPort(ctx context.Context) (int, error) {
	if d.opts.PublishFrom <= 0 {
		return 0, ErrPublishDisabled
	}
	list, err := d.List(ctx)
	if err != nil {
		return 0, err
	}
	used := map[int]bool{}
	for _, info := range list {
		used[info.HostPort] = true
	}
	for p := d.opts.PublishFrom; p <= d.opts.PublishTo; p++ {
		if !used[p] {
			return p, nil
		}
	}
	return 0, ErrPublishDisabled
}

func emptyTar() io.Reader {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	_ = tw.Close()
	return &buf
}

// detectUser returns the uid and gid commands run as.
func (d *Docker) detectUser(ctx context.Context, id string) (int, int, error) {
	res, err := d.execRaw(ctx, id, []string{"sh", "-c", "id -u; id -g"}, "/", 30*time.Second, 1024)
	if err != nil {
		return 0, 0, err
	}
	if res.ExitCode != 0 {
		return 0, 0, fmt.Errorf("exit code %d: %s", res.ExitCode, strings.TrimSpace(res.Output))
	}
	f := strings.Fields(res.Output)
	if len(f) < 2 {
		return 0, 0, nil // no id command: assume root
	}
	uid, _ := strconv.Atoi(f[0])
	gid, _ := strconv.Atoi(f[1])
	return uid, gid, nil
}

func (d *Docker) user(ctx context.Context, id string) (int, int, error) {
	d.mu.Lock()
	u, ok := d.users[id]
	d.mu.Unlock()
	if ok {
		return u[0], u[1], nil
	}
	uid, gid, err := d.detectUser(ctx, id)
	if err == nil {
		d.mu.Lock()
		d.users[id] = [2]int{uid, gid}
		d.mu.Unlock()
	}
	return uid, gid, err
}

// Remove force-removes a sandbox.
func (d *Docker) Remove(ctx context.Context, id string) error {
	c, err := d.inspect(ctx, id)
	if err != nil {
		return err
	}
	d.mu.Lock()
	delete(d.users, c.ID)
	d.mu.Unlock()
	// A tunnel shares the sandbox's network namespace and would outlive it.
	if err := d.removeTunnels(ctx, c.ID); err != nil {
		return err
	}
	err = d.call(ctx, http.MethodDelete, "/containers/"+c.ID, url.Values{"force": {"true"}, "v": {"true"}}, nil, nil)
	if isStatus(err, http.StatusNotFound) {
		return ErrNotFound
	}
	return err
}

// cleanRel validates a path relative to the workspace.
func cleanRel(p string) (string, error) {
	if p == "" || strings.ContainsRune(p, 0) || strings.HasPrefix(p, "/") || strings.Contains(p, "\\") {
		return "", fmt.Errorf("invalid path %q", truncate(p, 60))
	}
	c := path.Clean(p)
	if c == "." || c == ".." || strings.HasPrefix(c, "../") {
		return "", fmt.Errorf("invalid path %q", truncate(p, 60))
	}
	return c, nil
}

// Upload rewrites a tar archive of workspace-relative entries (regular
// files, directories and symlinks only) so it lands below Workspace owned by
// the sandbox's user, and streams it to the container.
func (d *Docker) Upload(ctx context.Context, id string, archive io.Reader) error {
	c, err := d.inspect(ctx, id)
	if err != nil {
		return err
	}
	uid, gid, err := d.user(ctx, c.ID)
	if err != nil {
		return err
	}
	pr, pw := io.Pipe()
	go func() { pw.CloseWithError(rewriteTar(archive, pw, uid, gid)) }()
	err = d.call(ctx, http.MethodPut, "/containers/"+c.ID+"/archive", url.Values{"path": {"/"}}, io.Reader(pr), nil)
	pr.CloseWithError(errors.New("upload ended"))
	return err
}

func rewriteTar(in io.Reader, out io.Writer, uid, gid int) error {
	tr := tar.NewReader(in)
	tw := tar.NewWriter(out)
	root := strings.TrimPrefix(Workspace, "/")
	dirs := map[string]bool{}
	dir := func(name string) error {
		if dirs[name] {
			return nil
		}
		dirs[name] = true
		return tw.WriteHeader(&tar.Header{Name: name + "/", Typeflag: tar.TypeDir, Mode: 0o755, Uid: uid, Gid: gid, ModTime: time.Now()})
	}
	if err := dir(root); err != nil {
		return err
	}
	var total int64
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("read archive: %w", err)
		}
		rel, err := cleanRel(strings.TrimSuffix(strings.TrimPrefix(h.Name, "./"), "/"))
		if err != nil {
			if strings.Trim(h.Name, "./") == "" {
				continue // the archive's own root
			}
			return err
		}
		// Parent directories first, owned by the sandbox's user.
		parts := strings.Split(rel, "/")
		for i := 1; i < len(parts); i++ {
			if err := dir(root + "/" + strings.Join(parts[:i], "/")); err != nil {
				return err
			}
		}
		name := root + "/" + rel
		out := &tar.Header{Name: name, Uid: uid, Gid: gid, ModTime: h.ModTime, Mode: h.Mode & 0o777}
		switch h.Typeflag {
		case tar.TypeDir:
			if err := dir(name); err != nil {
				return err
			}
			continue
		case tar.TypeSymlink:
			out.Typeflag, out.Linkname = tar.TypeSymlink, h.Linkname
		case tar.TypeReg:
			out.Typeflag, out.Size = tar.TypeReg, h.Size
			if total += h.Size; total > MaxUpload {
				return fmt.Errorf("the files are larger than the upload limit (%d MiB)", MaxUpload>>20)
			}
		default:
			continue // hard links, devices, fifos: never
		}
		if err := tw.WriteHeader(out); err != nil {
			return err
		}
		if out.Typeflag == tar.TypeReg {
			if _, err := io.CopyN(tw, tr, h.Size); err != nil {
				return err
			}
		}
	}
	return tw.Close()
}

// DeleteFiles removes workspace files.
func (d *Docker) DeleteFiles(ctx context.Context, id string, paths []string) error {
	c, err := d.inspect(ctx, id)
	if err != nil {
		return err
	}
	cmd := []string{"rm", "-f", "--"}
	for _, p := range paths {
		rel, err := cleanRel(p)
		if err != nil {
			return err
		}
		cmd = append(cmd, rel)
	}
	res, err := d.execRaw(ctx, c.ID, cmd, Workspace, time.Minute, 4096)
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("delete files: %s", strings.TrimSpace(res.Output))
	}
	return nil
}

// runWrapper records the command's process ID (its process group, since
// every exec starts a new one) so a timeout can kill the whole group, then
// replaces itself with the command. $1 is the pid file, $2 the command
// line, the rest are its positional parameters.
const runWrapper = `{ echo $$ > "$1"; } 2>/dev/null; c=$2; shift 2; exec sh -c "$c" sh "$@"`

// killGroup kills the process group whose leader's PID is in file $1.
const killGroup = `p=$(cat "$1" 2>/dev/null) || exit 0; kill -KILL -- "-$p" 2>/dev/null || kill -KILL "$p" 2>/dev/null; rm -f "$1"; exit 0`

// Exec runs a command in the workspace and waits for it, killing its
// process group at the timeout or when ctx ends.
func (d *Docker) Exec(ctx context.Context, id string, req ExecRequest) (ExecResult, error) {
	c, err := d.inspect(ctx, id)
	if err != nil {
		return ExecResult{}, err
	}
	timeout := req.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	pid := "/tmp/.copperforge-" + randomHex(8) + ".pid"
	cmd := append([]string{"sh", "-c", runWrapper, "copperforge", pid, req.Command}, req.Args...)
	return d.execKill(ctx, c.ID, cmd, Workspace, timeout, MaxOutput, pid)
}

// execRaw runs an internal command (no pid file, nothing to kill).
func (d *Docker) execRaw(ctx context.Context, id string, cmd []string, dir string, timeout time.Duration, max int) (ExecResult, error) {
	return d.execKill(ctx, id, cmd, dir, timeout, max, "")
}

func (d *Docker) execKill(ctx context.Context, id string, cmd []string, dir string, timeout time.Duration, max int, pidFile string) (ExecResult, error) {
	start := time.Now()
	var created struct {
		ID string `json:"Id"`
	}
	if err := d.call(ctx, http.MethodPost, "/containers/"+id+"/exec", nil, map[string]any{
		"Cmd": cmd, "AttachStdout": true, "AttachStderr": true, "WorkingDir": dir,
	}, &created); err != nil {
		if isStatus(err, http.StatusNotFound) {
			return ExecResult{}, ErrNotFound
		}
		return ExecResult{}, err
	}
	// The stream is read on a context of its own, so a timeout can first
	// kill the process group and then still collect the last output.
	streamCtx, stopStream := context.WithCancel(context.WithoutCancel(ctx))
	defer stopStream()
	resp, err := d.request(streamCtx, http.MethodPost, "/exec/"+created.ID+"/start", nil, map[string]any{"Detach": false, "Tty": false})
	if err != nil {
		return ExecResult{}, err
	}
	if resp.StatusCode >= 300 {
		defer resp.Body.Close()
		return ExecResult{}, dockerError(resp)
	}
	out := &tailBuffer{max: max}
	done := make(chan error, 1)
	go func() {
		defer resp.Body.Close()
		done <- demux(resp.Body, out)
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	res := ExecResult{}
	select {
	case <-done:
	case <-timer.C:
		res.TimedOut = true
	case <-ctx.Done():
		res.TimedOut = true
	}
	if res.TimedOut {
		if pidFile != "" {
			bg, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			_, _ = d.execRaw(bg, id, []string{"sh", "-c", killGroup, "copperforge", pidFile}, "/", 20*time.Second, 1024)
			cancel()
		}
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			stopStream()
			<-done
		}
	}
	res.Output, res.Truncated = out.String(), out.dropped
	res.Duration = time.Since(start)
	var ins struct {
		Running  bool `json:"Running"`
		ExitCode int  `json:"ExitCode"`
	}
	bg, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if err := d.call(bg, http.MethodGet, "/exec/"+created.ID+"/json", nil, nil, &ins); err != nil {
		return res, err
	}
	res.ExitCode = ins.ExitCode
	if ins.Running || res.TimedOut {
		res.TimedOut = true
		if res.ExitCode == 0 {
			res.ExitCode = -1
		}
	}
	if ctx.Err() != nil {
		return res, ctx.Err()
	}
	return res, nil
}

// demux copies Docker's multiplexed stdout/stderr frames into w.
func demux(r io.Reader, w io.Writer) error {
	br := bufio.NewReaderSize(r, 32<<10)
	hdr := make([]byte, 8)
	for {
		if _, err := io.ReadFull(br, hdr); err != nil {
			if err == io.EOF || errors.Is(err, io.ErrUnexpectedEOF) {
				return nil
			}
			return err
		}
		n := int64(binary.BigEndian.Uint32(hdr[4:]))
		if _, err := io.CopyN(w, br, n); err != nil {
			return err
		}
	}
}

// tailBuffer keeps the last max bytes written to it.
type tailBuffer struct {
	mu      sync.Mutex
	max     int
	buf     []byte
	dropped bool
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if over := len(t.buf) - t.max; over > 0 {
		t.buf = append(t.buf[:0], t.buf[over:]...)
		t.dropped = true
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf)
}

// Start runs a command in the background, replacing the previous one; its
// output goes to the sandbox's log file.
func (d *Docker) Start(ctx context.Context, id string, req ExecRequest) error {
	c, err := d.inspect(ctx, id)
	if err != nil {
		return err
	}
	if _, err := d.execRaw(ctx, c.ID, []string{"sh", "-c", killGroup, "copperforge", devPidFile}, "/", 30*time.Second, 1024); err != nil {
		return err
	}
	script := `{ echo $$ > "$1"; } 2>/dev/null; c=$2; shift 2; exec sh -c "$c" sh "$@" > ` + devLogFile + ` 2>&1`
	cmd := append([]string{"sh", "-c", script, "copperforge", devPidFile, req.Command}, req.Args...)
	var created struct {
		ID string `json:"Id"`
	}
	if err := d.call(ctx, http.MethodPost, "/containers/"+c.ID+"/exec", nil, map[string]any{
		"Cmd": cmd, "AttachStdout": false, "AttachStderr": false, "WorkingDir": Workspace,
	}, &created); err != nil {
		return err
	}
	return d.call(ctx, http.MethodPost, "/exec/"+created.ID+"/start", nil, map[string]any{"Detach": true, "Tty": false}, nil)
}

// Logs returns the tail of the background command's output.
func (d *Docker) Logs(ctx context.Context, id string, max int) (string, error) {
	c, err := d.inspect(ctx, id)
	if err != nil {
		return "", err
	}
	if max <= 0 || max > MaxOutput {
		max = MaxOutput
	}
	res, err := d.execRaw(ctx, c.ID, []string{"sh", "-c", `tail -c "$1" "$2" 2>/dev/null || true`, "copperforge", strconv.Itoa(max), devLogFile}, "/", 30*time.Second, max)
	return res.Output, err
}

// Target returns the address HTTP for a sandbox is proxied to.
func (d *Docker) Target(ctx context.Context, id string) (*url.URL, error) {
	c, err := d.inspect(ctx, id)
	if err != nil {
		return nil, err
	}
	port, _ := strconv.Atoi(c.Config.Labels[labelPort])
	if port <= 0 {
		return nil, errors.New("the sandbox has no port to proxy to")
	}
	n, ok := c.NetworkSettings.Networks[d.opts.Network]
	if !ok || n.IPAddress == "" {
		return nil, fmt.Errorf("the sandbox is not on network %q", d.opts.Network)
	}
	return &url.URL{Scheme: "http", Host: net.JoinHostPort(n.IPAddress, strconv.Itoa(port))}, nil
}
