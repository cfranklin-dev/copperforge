package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// Cloudflare tunnels (issue #109): a project's container dev server can be
// exposed at the administrator's own Cloudflare hostname by a cloudflared
// container running next to it. The runner builds that container entirely
// itself; the caller supplies the tunnel token and nothing else:
//
//   - the image is the runner's TunnelImage (pinned by digest), the command
//     is fixed (`cloudflared --no-autoupdate tunnel --metrics <loopback> run`);
//   - it joins the dev sandbox's network namespace (NetworkMode
//     container:<id>), so it reaches the dev server at localhost:<port> and
//     nothing the dev sandbox could not reach already; it has no address,
//     published port or network of its own;
//   - no binds, not privileged, every capability dropped, read-only root
//     file system, no new privileges, fixed memory/CPU/process limits, no
//     container logs;
//   - the token is passed only as TUNNEL_TOKEN in its environment, never on
//     the command line (cloudflared's metrics server shows the command
//     line, and it is reachable from the dev sandbox's loopback), never in
//     a reply, a label or a log line.
//
// Tunnel containers carry the sandbox label (so every ID is still checked
// with inspect) plus labelParent, are left out of List and the sandbox
// count, and are removed with their dev sandbox (Remove) or by the reaper
// once it is gone.

// tunnelBody is the Engine API create request for a dev sandbox's tunnel.
func (d *Docker) tunnelBody(parent container, token string) map[string]any {
	l := parent.Config.Labels
	mem := int64(tunnelMemoryMB) << 20
	return map[string]any{
		"Image":      d.opts.TunnelImage,
		"Entrypoint": []string{"cloudflared"},
		"Cmd":        []string{"--no-autoupdate", "tunnel", "--metrics", tunnelMetrics, "run"},
		"Env":        []string{"TUNNEL_TOKEN=" + token},
		"User":       "65532:65532", // the image's nonroot user
		"Labels": map[string]string{
			LabelSandbox: d.opts.Instance,
			labelKind:    kindTunnel,
			labelParent:  parent.ID,
			labelOwner:   l[labelOwner],
			labelProject: l[labelProject],
		},
		"HostConfig": map[string]any{
			"NetworkMode":    "container:" + parent.ID,
			"Memory":         mem,
			"MemorySwap":     mem,
			"NanoCpus":       int64(tunnelCPUs * 1e9),
			"PidsLimit":      int64(tunnelPids),
			"CapDrop":        []string{"ALL"},
			"SecurityOpt":    []string{"no-new-privileges"},
			"Privileged":     false,
			"ReadonlyRootfs": true,
			"Tmpfs":          map[string]string{"/tmp": "rw,noexec,nosuid,size=16m"},
			"LogConfig":      map[string]any{"Type": "none"},
			"RestartPolicy":  map[string]any{"Name": "no"},
		},
	}
}

// tunnelsOf returns the IDs of a dev sandbox's tunnel containers.
func (d *Docker) tunnelsOf(ctx context.Context, parentID string) ([]string, error) {
	filters, _ := json.Marshal(map[string][]string{"label": {
		LabelSandbox + "=" + d.opts.Instance, labelKind + "=" + kindTunnel, labelParent + "=" + parentID,
	}})
	var list []struct {
		ID     string            `json:"Id"`
		Labels map[string]string `json:"Labels"`
	}
	if err := d.call(ctx, http.MethodGet, "/containers/json", url.Values{"all": {"true"}, "filters": {string(filters)}}, nil, &list); err != nil {
		return nil, err
	}
	var ids []string
	for _, c := range list {
		if c.Labels[LabelSandbox] == d.opts.Instance && c.Labels[labelKind] == kindTunnel && c.Labels[labelParent] == parentID {
			ids = append(ids, c.ID)
		}
	}
	return ids, nil
}

// removeTunnels force-removes a dev sandbox's tunnel containers.
func (d *Docker) removeTunnels(ctx context.Context, parentID string) error {
	ids, err := d.tunnelsOf(ctx, parentID)
	if err != nil {
		return err
	}
	for _, id := range ids {
		c, err := d.inspectAny(ctx, id)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		if c.Config.Labels[labelKind] != kindTunnel {
			continue
		}
		err = d.call(ctx, http.MethodDelete, "/containers/"+c.ID, url.Values{"force": {"true"}, "v": {"true"}}, nil, nil)
		if err != nil && !isStatus(err, http.StatusNotFound) {
			return err
		}
	}
	return nil
}

// tunnelParent returns the dev sandbox a tunnel may join.
func (d *Docker) tunnelParent(ctx context.Context, id string) (container, error) {
	c, err := d.inspect(ctx, id)
	if err != nil {
		return c, err
	}
	if c.Config.Labels[labelKind] != KindDev {
		return c, errors.New("only a dev server sandbox can have a tunnel")
	}
	if port, _ := strconv.Atoi(c.Config.Labels[labelPort]); port <= 0 {
		return c, errors.New("the dev server sandbox has no port for a tunnel")
	}
	return c, nil
}

// StartTunnel starts a cloudflared container beside dev sandbox id,
// replacing any it had.
func (d *Docker) StartTunnel(ctx context.Context, id, token string) (TunnelInfo, error) {
	if d.opts.TunnelImage == "" {
		return TunnelInfo{}, ErrTunnelDisabled
	}
	if !ValidTunnelToken(token) {
		return TunnelInfo{}, errors.New("invalid tunnel token")
	}
	parent, err := d.tunnelParent(ctx, id)
	if err != nil {
		return TunnelInfo{}, err
	}
	if !parent.State.Running {
		return TunnelInfo{}, errors.New("the dev server sandbox is not running")
	}
	d.tunnelMu.Lock()
	defer d.tunnelMu.Unlock()
	if err := d.removeTunnels(ctx, parent.ID); err != nil {
		return TunnelInfo{}, err
	}
	if err := d.ensureImage(ctx, d.opts.TunnelImage); err != nil {
		return TunnelInfo{}, err
	}
	owner := parent.Config.Labels[labelOwner]
	if !ownerRe.MatchString(owner) {
		owner = "dev"
	}
	var created struct {
		ID string `json:"Id"`
	}
	name := "copperforge-tunnel-" + owner + "-" + randomHex(3)
	if err := d.call(ctx, http.MethodPost, "/containers/create", url.Values{"name": {name}}, d.tunnelBody(parent, token), &created); err != nil {
		return TunnelInfo{}, fmt.Errorf("create the tunnel: %s", ScrubSecret(err.Error(), token))
	}
	if err := d.call(ctx, http.MethodPost, "/containers/"+created.ID+"/start", nil, nil, nil); err != nil {
		_ = d.call(context.WithoutCancel(ctx), http.MethodDelete, "/containers/"+created.ID, url.Values{"force": {"true"}}, nil, nil)
		return TunnelInfo{}, fmt.Errorf("start the tunnel: %s", ScrubSecret(err.Error(), token))
	}
	// A refused token makes cloudflared exit within moments; report that
	// rather than a container that is about to stop.
	for i := 0; ; i++ {
		info, err := d.tunnelInfo(ctx, created.ID)
		if err != nil || !info.Running || i >= int(tunnelSettle/tunnelPoll) {
			return info, err
		}
		select {
		case <-ctx.Done():
			return info, nil
		case <-time.After(tunnelPoll):
		}
	}
}

// How long StartTunnel watches a new tunnel for an early exit (variables
// so tests can skip the wait).
var (
	tunnelSettle = 3 * time.Second
	tunnelPoll   = 500 * time.Millisecond
)

// tunnelInfo reports a tunnel container's state: nothing from its
// configuration (the environment holds the token) is copied out.
func (d *Docker) tunnelInfo(ctx context.Context, id string) (TunnelInfo, error) {
	c, err := d.inspectAny(ctx, id)
	if err != nil {
		return TunnelInfo{}, err
	}
	if c.Config.Labels[labelKind] != kindTunnel {
		return TunnelInfo{}, ErrNotFound
	}
	started, _ := time.Parse(time.RFC3339Nano, c.State.StartedAt)
	return TunnelInfo{Running: c.State.Running, ExitCode: c.State.ExitCode, Image: c.Config.Image, Started: started.UTC()}, nil
}

// Tunnel reports dev sandbox id's tunnel; ErrNotFound when it has none.
func (d *Docker) Tunnel(ctx context.Context, id string) (TunnelInfo, error) {
	parent, err := d.inspect(ctx, id)
	if err != nil {
		return TunnelInfo{}, err
	}
	ids, err := d.tunnelsOf(ctx, parent.ID)
	if err != nil {
		return TunnelInfo{}, err
	}
	if len(ids) == 0 {
		return TunnelInfo{}, ErrNotFound
	}
	return d.tunnelInfo(ctx, ids[0])
}

// StopTunnel removes dev sandbox id's tunnel.
func (d *Docker) StopTunnel(ctx context.Context, id string) error {
	parent, err := d.inspect(ctx, id)
	if err != nil {
		return err
	}
	d.tunnelMu.Lock()
	defer d.tunnelMu.Unlock()
	return d.removeTunnels(ctx, parent.ID)
}

// ReapTunnels removes tunnel containers whose dev sandbox is gone or no
// longer running.
func (d *Docker) ReapTunnels(ctx context.Context) (int, error) {
	filters, _ := json.Marshal(map[string][]string{"label": {LabelSandbox + "=" + d.opts.Instance, labelKind + "=" + kindTunnel}})
	var list []struct {
		ID     string            `json:"Id"`
		Labels map[string]string `json:"Labels"`
	}
	if err := d.call(ctx, http.MethodGet, "/containers/json", url.Values{"all": {"true"}, "filters": {string(filters)}}, nil, &list); err != nil {
		return 0, err
	}
	n := 0
	var errs []error
	for _, t := range list {
		if t.Labels[LabelSandbox] != d.opts.Instance || t.Labels[labelKind] != kindTunnel {
			continue
		}
		parent, err := d.inspect(ctx, t.Labels[labelParent])
		if err == nil && parent.State.Running {
			continue
		}
		if err != nil && !errors.Is(err, ErrNotFound) {
			errs = append(errs, err)
			continue
		}
		err = d.call(ctx, http.MethodDelete, "/containers/"+url.PathEscape(t.ID), url.Values{"force": {"true"}, "v": {"true"}}, nil, nil)
		if err != nil && !isStatus(err, http.StatusNotFound) {
			errs = append(errs, err)
			continue
		}
		n++
	}
	return n, errors.Join(errs...)
}
