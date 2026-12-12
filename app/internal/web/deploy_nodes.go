package web

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"copperforge/internal/deploy"
	"copperforge/internal/nodeproto"
	"copperforge/internal/nodes"
	"copperforge/internal/store"
)

// Deploying to nodes (issue #126 phase 5): deployNodes is the pipeline's
// deploy.NodeRunner over the node hub, and deployArchives holds each
// running deployment's archive for its node to download once it is
// offered (GET /agent/deployments/{id}/archive, signed by the node).

// maxArchiveServes bounds how often a node may download one release.
const maxArchiveServes = 3

// deployArchive is an offered release.
type deployArchive struct {
	nodeID int64
	data   []byte
	serves int
}

// deployArchives are the offered releases by deployment.
type deployArchives struct {
	mu sync.Mutex
	m  map[int64]*deployArchive
}

// deployNodes implements deploy.NodeRunner.
type deployNodes struct{ s *Server }

// Node implements deploy.NodeRunner.
func (d deployNodes) Node(ctx context.Context, id int64) (store.Node, bool, error) {
	n, err := d.s.store.GetNode(ctx, id)
	return n, err == nil && d.s.nodeHub.Connected(id), err
}

// Firewall implements deploy.NodeRunner: the node's own ports plus every
// project's public port on it, applied by the firewall step alone.
func (d deployNodes) Firewall(ctx context.Context, nodeID int64, out io.Writer) error {
	n, err := d.s.store.GetNode(ctx, nodeID)
	if err != nil {
		return err
	}
	cfg := d.s.nodeSetupConfig(ctx, n)
	return retryFirewall(ctx, out, func() (string, error) {
		fctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
		defer cancel()
		res, err := d.s.nodeHub.Firewall(fctx, nodeID, cfg)
		return res.Error, err
	})
}

// retryFirewall runs the firewall step, waiting while a setup holds the
// node's setup lock (right after approval, or another project's
// deployment) rather than failing, up to firewallWait.
func retryFirewall(ctx context.Context, out io.Writer, call func() (string, error)) error {
	deadline := time.Now().Add(firewallWait)
	waiting := false
	for {
		msg, err := call()
		switch {
		case err != nil:
			return err
		case msg == "":
			return nil
		case !strings.Contains(msg, "a setup is running") || time.Now().After(deadline):
			return errors.New(msg)
		}
		if !waiting {
			waiting = true
			fmt.Fprintf(out, "A setup is running on the node; waiting for it to end (at most %s) before opening the port\n", firewallWait)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(firewallRetry):
		}
	}
}

// How long a deployment waits for a node's setup before opening its port.
var (
	firewallWait  = 15 * time.Minute
	firewallRetry = 5 * time.Second
)

// Exec implements deploy.NodeRunner.
func (d deployNodes) Exec(ctx context.Context, nodeID int64, req nodeproto.AppExec, out io.Writer) (nodeproto.AppExecDone, error) {
	done, err := d.s.nodeHub.Exec(ctx, nodeID, req, out)
	if errors.Is(err, nodes.ErrDisconnected) {
		err = fmt.Errorf("%w: %w", deploy.ErrNodeDisconnected, err)
	}
	return done, err
}

// OfferRelease implements deploy.NodeRunner.
func (d deployNodes) OfferRelease(deploymentID, nodeID int64, data []byte) (nodeproto.Release, func()) {
	a := &d.s.archives
	a.mu.Lock()
	if a.m == nil {
		a.m = map[int64]*deployArchive{}
	}
	a.m[deploymentID] = &deployArchive{nodeID: nodeID, data: data}
	a.mu.Unlock()
	sum := sha256.Sum256(data)
	return nodeproto.Release{DeploymentID: deploymentID, SHA256: hex.EncodeToString(sum[:]), Size: int64(len(data))}, func() {
		a.mu.Lock()
		delete(a.m, deploymentID)
		a.mu.Unlock()
	}
}

// handleAgentArchive serves a deployment's release to its node: a signed
// request from that node, while the deployment offers it, a few times at
// most.
func (s *Server) handleAgentArchive(w http.ResponseWriter, r *http.Request) {
	depID, ok := pathID(r, "id")
	nodeID, err1 := strconv.ParseInt(r.Header.Get(nodeproto.HeaderNode), 10, 64)
	ts, err2 := strconv.ParseInt(r.Header.Get(nodeproto.HeaderTime), 10, 64)
	if !ok || err1 != nil || err2 != nil || nodeID <= 0 || !nodeproto.FreshTime(ts, time.Now()) {
		agentError(w, http.StatusForbidden, "not allowed")
		return
	}
	n, err := s.store.GetNode(r.Context(), nodeID)
	if err != nil || n.Status != store.NodeActive {
		agentError(w, http.StatusForbidden, "not allowed")
		return
	}
	pub, err := nodeproto.ParsePublicKey(n.PublicKey)
	if err != nil || !nodeproto.Verify(pub, nodeproto.ArchiveMessage(nodeID, depID, ts), r.Header.Get(nodeproto.HeaderSig)) {
		agentError(w, http.StatusForbidden, "not allowed")
		return
	}
	s.archives.mu.Lock()
	a := s.archives.m[depID]
	var data []byte
	if a != nil && a.nodeID == nodeID && a.serves < maxArchiveServes {
		a.serves++
		data = a.data
	}
	s.archives.mu.Unlock()
	if data == nil {
		agentError(w, http.StatusNotFound, "no release is offered to this node for that deployment")
		return
	}
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	_, _ = w.Write(data)
}

// nodeSetupConfig is what a node's agent sets up: its settings, with every
// project's public port on it added to the firewall's ports, so a setup
// re-run never closes a deployed app's port.
func (s *Server) nodeSetupConfig(ctx context.Context, n store.Node) nodeproto.SetupConfig {
	cfg := setupConfigOf(n)
	if _, err := s.store.GetTunnel(ctx, n.ID); err == nil {
		cfg.Tunnel = true // issue #142: cloudflared's user service needs lingering
	}
	apps, err := s.store.NodeApps(ctx, n.ID)
	if err != nil {
		return cfg
	}
	// Apps published only through the node's tunnel keep their port closed.
	closed, _ := s.store.TunnelOnlyApps(ctx, n.ID)
	seen := map[nodeproto.FirewallPort]bool{}
	for _, p := range cfg.ExtraPorts {
		seen[p] = true
	}
	for _, a := range apps {
		if closed[store.AppKey(a.ProjectID, a.Env)] {
			continue
		}
		// Every public port of the app's container template (issue #143);
		// a tunnel-only app keeps them all closed.
		ports := a.Ports()
		if a.Env == store.EnvDev {
			// A reconcile's trial deployment (issue #178) may publish others.
			if t, ok := s.store.ReconcileTemplate(ctx, a.ProjectID); ok {
				c := store.TemplateConfig(store.DeployConfig{}, t)
				ports = append(slices.Clip(ports), c.PortsFor(store.EnvDev)...)
			}
		}
		for _, pp := range ports {
			p := nodeproto.FirewallPort{Port: pp.Port, Proto: pp.Proto}
			if p.Port < 1 || p.Port > 65535 || seen[p] || (p.Proto == "tcp" && (p.Port == 80 || p.Port == 443)) || len(cfg.ExtraPorts) >= nodeproto.MaxExtraPorts {
				continue
			}
			seen[p] = true
			cfg.ExtraPorts = append(cfg.ExtraPorts, p)
		}
	}
	return cfg
}

// deployNodeOption is a node offered for prod or dev on the Deploy tab.
type deployNodeOption struct {
	ID       int64
	Name     string
	Disabled string // why it cannot be picked ("" = it can)
}

// deployNodeOptions lists the nodes of a role for the Deploy tab.
func (s *Server) deployNodeOptions(ctx context.Context, role string) ([]deployNodeOption, error) {
	list, err := s.store.ListNodes(ctx)
	if err != nil {
		return nil, err
	}
	var out []deployNodeOption
	for _, n := range list {
		if n.Role != role {
			continue
		}
		o := deployNodeOption{ID: n.ID, Name: n.Name}
		switch {
		case n.Status != store.NodeActive:
			o.Disabled = "not approved yet"
		case !n.Docker:
			o.Disabled = "Docker is off"
		}
		out = append(out, o)
	}
	return out, nil
}

// errDeployNodeUnset is returned when a deployment's environment has no node.
var errDeployNodeUnset = errors.New("no node is set for that environment")

var _ deploy.NodeRunner = deployNodes{}
