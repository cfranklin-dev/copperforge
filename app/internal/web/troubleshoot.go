package web

import (
	"context"
	"errors"
	"fmt"
	"html/template"
	"net/http"

	"copperforge/internal/deploy"
	"copperforge/internal/llm"
	"copperforge/internal/store"
)

// Deployment troubleshooting (issue #114): "Troubleshoot with Claude" on a
// deployment page starts a background session (package deploy,
// Pipeline.Troubleshoot) in which Claude reads the deployment's log and
// settings and runs fixed read-only diagnostics on the node through its
// agent, as coppersmith (issue #126).
// The page polls the #deploy-troubleshoot section until the report is in.
// The web layer never touches the deployment secrets.

// troubleshootView is the troubleshooting section of a deployment page.
type troubleshootView struct {
	D      store.Deployment
	T      *store.Troubleshoot // latest session, nil when none
	CanRun bool                // an API key is set
	Model  string              // the model's display name
}

// Report renders the report's Markdown (escaped first, like the Docs tab).
func (v troubleshootView) Report() template.HTML {
	if v.T == nil {
		return ""
	}
	return renderMarkdown(v.T.Report)
}

func (s *Server) loadTroubleshoot(ctx context.Context, d store.Deployment) (troubleshootView, error) {
	v := troubleshootView{D: d, Model: llm.Lookup(s.catalog(ctx), deploy.TroubleshootModel).DisplayName}
	key, _ := s.APIKey(ctx)
	v.CanRun = key != ""
	t, err := s.store.LatestTroubleshoot(ctx, d.ID)
	switch {
	case err == nil:
		v.T = &t
	case !errors.Is(err, store.ErrNotFound):
		return v, err
	}
	return v, nil
}

// handleTroubleshootStart starts a troubleshooting session of a deployment
// that has ended, after a person confirmed it.
func (s *Server) handleTroubleshootStart(w http.ResponseWriter, r *http.Request) {
	v, ok := s.loadDeployment(w, r)
	if !ok {
		return
	}
	back := "/deployments/" + itoa64(v.D.ID) + "#deploy-troubleshoot"
	if r.PostFormValue("confirm") != "yes" {
		s.errorPage(w, r, http.StatusBadRequest, "Troubleshooting needs confirmation: use the button on the deployment page.")
		return
	}
	ctx := r.Context()
	switch key, _ := s.APIKey(ctx); {
	case v.D.Active():
		s.setFlash(w, r, "warn", "Wait for the deployment to end before troubleshooting it.")
		s.redirect(w, r, back)
		return
	case key == "":
		s.setFlash(w, r, "error", llm.ErrNoAPIKey.Error()+".")
		s.redirect(w, r, back)
		return
	}
	id, err := s.store.CreateTroubleshoot(ctx, v.D.ID)
	if errors.Is(err, store.ErrConflict) {
		s.setFlash(w, r, "warn", "Claude is already troubleshooting this deployment.")
		s.redirect(w, r, back)
		return
	} else if err != nil {
		s.storeError(w, r, err)
		return
	}
	_ = s.store.AddProjectEvent(ctx, v.D.ProjectID, "info", "deploy.troubleshoot_started",
		fmt.Sprintf("Claude is troubleshooting deployment #%d", v.D.ID))
	// Under chatCtx (ends on shutdown), keeping the person as the actor of
	// the closing event (issue #96).
	tctx := s.chatCtx
	if a, ok := store.ActorFrom(ctx); ok {
		tctx = store.WithActor(tctx, a)
	}
	s.chatWG.Add(1)
	go func() {
		defer s.chatWG.Done()
		s.deployer.Troubleshoot(tctx, id)
	}()
	s.redirect(w, r, back)
}

// handleTroubleshootPanel re-renders the troubleshooting section; the page
// polls it while a session runs.
func (s *Server) handleTroubleshootPanel(w http.ResponseWriter, r *http.Request) {
	v, ok := s.loadDeployment(w, r)
	if !ok {
		return
	}
	if err := s.withTroubleshoot(r.Context(), &v); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.fragment(w, r, http.StatusOK, "deployment", "deploy-troubleshoot", v)
}

func (s *Server) withTroubleshoot(ctx context.Context, v *deploymentView) error {
	t, err := s.loadTroubleshoot(ctx, v.D)
	v.Trouble = t
	return err
}
