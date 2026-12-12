package web

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"copperforge/internal/analyze"
	"copperforge/internal/compose"
	"copperforge/internal/deploy"
	"copperforge/internal/llm"
	"copperforge/internal/prompt"
	"copperforge/internal/store"
)

// Deployment settings autofill (issue #115): "Autofill with Claude" in the
// Deployment settings section of the Deploy tab. Claude Sonnet reads the
// repository and suggests the repository-dependent settings (deployment
// type, app port, app directory, public port, health check URL). It runs
// in the background like the sandbox autofill (issue #98) and only refills
// the form: nothing is saved, and the nodes, prod branch, review policy
// and on/off switch always keep the values the person posted, because
// repository text is untrusted. Only the two node types are applied
// (issue #126).

// deployAutofillTimeout bounds one autofill.
const deployAutofillTimeout = 5 * time.Minute

// handleDeployAutofill starts the autofill and answers with the Deploy tab,
// which polls handleDeployAutofillPoll until the suggestion refills the
// form.
func (s *Server) handleDeployAutofill(w http.ResponseWriter, r *http.Request) {
	d, ok := s.loadProjectTab(w, r, "deploy")
	if !ok {
		return
	}
	ctx := r.Context()
	p := d.Project
	f := newForm(r)
	confirmed := f.Get("confirm") == "yes"
	// Never keep the CSRF token in the job's form.
	for _, k := range []string{"confirm", "csrf_token", "api_token", "clear_token"} {
		f.Values.Del(k)
	}
	render := func(status int, af *autofillState) {
		var err error
		if d.Deploy, err = s.loadDeployTab(ctx, p, &f); err != nil {
			s.serverError(w, r, err)
			return
		}
		d.Deploy.Autofill = af
		s.renderProjectTabStatus(w, r, d, status)
	}
	switch key, _ := s.APIKey(ctx); {
	case !confirmed:
		render(http.StatusBadRequest, &autofillState{Error: "confirm the autofill first."})
		return
	case key == "":
		render(http.StatusOK, &autofillState{Error: llm.ErrNoAPIKey.Error() + "."})
		return
	}
	target := store.TargetNode
	dir := store.AppDirName(f.Get("deploy_dir"), p.Name)
	job, started := s.deployAutofills.start(p.ID, f.Values)
	if !started {
		render(http.StatusOK, &autofillState{Running: true})
		return
	}
	ectx := context.WithoutCancel(ctx) // events keep the actor (issue #96)
	s.chatWG.Add(1)
	go func() {
		defer s.chatWG.Done()
		actx, cancel := context.WithTimeout(s.chatCtx, deployAutofillTimeout)
		defer cancel()
		sug, failure := s.suggestDeploy(actx, p.ID, target, dir)
		s.deployAutofills.finish(job, sug, failure)
		if failure != "" {
			_ = s.store.AddProjectEvent(ectx, p.ID, "warn", "deploy.autofill_failed", "Deployment settings autofill failed: "+failure)
			return
		}
		_ = s.store.AddProjectEvent(ectx, p.ID, "info", "deploy.autofilled", analyze.ModelName+" suggested deployment settings; not saved yet")
	}()
	_ = s.store.AddProjectEvent(ctx, p.ID, "info", "deploy.autofill_started", analyze.ModelName+" is suggesting deployment settings")
	render(http.StatusOK, &autofillState{Running: true})
}

// handleDeployAutofillPoll answers 204 (no swap) while the autofill runs,
// then the Deploy tab with its result.
func (s *Server) handleDeployAutofillPoll(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r, "id")
	if !ok {
		s.notFound(w, r)
		return
	}
	if s.deployAutofills.running(id) {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	s.handleProjectDeploy(w, r)
}

// applyDeployAutofill shows a project's autofill on the Deploy tab once: a
// running one as a polling notice, a finished one as the form refilled
// with the suggestion and checked like Save would, or as the failure.
func (s *Server) applyDeployAutofill(ctx context.Context, p store.Project, t *deployTab) {
	job, ok := s.deployAutofills.take(p.ID)
	if !ok {
		return
	}
	if !job.done {
		t.Autofill = &autofillState{Running: true}
		return
	}
	// The posted form over the saved settings: a suggested type or the
	// target may reveal fields the post did not hold (issue #123).
	f := overlayDeployForm(t.Form, job.form)
	t.Form = f
	if job.failure != "" {
		t.Autofill = &autofillState{Error: job.failure}
		return
	}
	sug := job.sug
	notes := sug.Notes
	// The suggested type and ports become a container template proposal
	// (issue #143), accepted or rejected on the Docker tab like a run's.
	switch {
	case sug.Kind == store.DeployContainer || sug.Kind == store.DeployStaticDocker:
		if note := s.autofillProposal(ctx, p, t.Config, sug); note != "" {
			notes = strings.TrimSpace(notes + " " + note)
		}
	case sug.Kind != "":
		notes = strings.TrimSpace(notes + " (Claude suggested the " + deploy.KindName(sug.Kind) + " type, which nodes cannot run; no container template was proposed.)")
	}
	if sug.DeployDir != "" {
		f.Values.Set("deploy_dir", sug.DeployDir)
	}
	if sug.HealthURL != "" {
		f.Values.Set("health_url", sug.HealthURL)
	}
	deployFromForm(f, p, t.Config) // field errors, as Save would give
	t.Autofill = &autofillState{Done: true, Notes: notes}
}

// autofillProposal turns the autofill's suggested type and ports into a
// container template proposal, unless it matches the current template;
// it returns a note for the form.
func (s *Server) autofillProposal(ctx context.Context, p store.Project, cfg store.DeployConfig, sug analyze.DeploySuggestion) string {
	appPort, prodPort := sug.AppPort, sug.StaticPort
	if appPort <= 0 {
		appPort = cfg.AppPort
	}
	if prodPort <= 0 {
		prodPort = cfg.StaticPort
	}
	spec := compose.FromLegacy(sug.Kind, appPort, prodPort, cfg.DevPort, cfg.Database, cfg.DBMajor)
	if cur, err := s.store.GetContainerTemplate(ctx, p.ID); err == nil && cur.Spec.JSON() == spec.JSON() {
		return "(The suggested containers match the current container template.)"
	}
	id, err := s.store.CreateTemplateProposal(ctx, store.TemplateProposal{ProjectID: p.ID, Source: store.ProposalFromAutofill, Spec: spec,
		Summary: "Suggested by the deployment autofill: " + deploy.KindName(sug.Kind) + "."})
	if err != nil {
		return "(The suggested container template could not be saved as a proposal: " + err.Error() + ".)"
	}
	_ = s.store.AddProjectEvent(ctx, p.ID, "info", "docker.proposal", fmt.Sprintf("The deployment autofill proposed a container template (#%d)", id))
	return fmt.Sprintf("Claude also suggested containers (%s): see proposal #%d on the Docker tab.", deploy.KindName(sug.Kind), id)
}

// suggestDeploy reads the project's repository and asks Claude for its
// deployment settings. On failure it returns the reason.
func (s *Server) suggestDeploy(ctx context.Context, id int64, target, dir string) (analyze.DeploySuggestion, string) {
	var none analyze.DeploySuggestion
	p, proj, err := s.repos.LoadProject(ctx, id)
	if err != nil {
		return none, "could not load the project"
	}
	rctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	imp, err := s.repos.Manager().ReadSandboxMaterial(rctx, proj)
	cancel()
	switch {
	case err != nil:
		return none, "could not read the repository: " + err.Error()
	case imp.Empty:
		return none, "Copperforge's copy of the repository has nothing on branch " + p.DefaultBranch +
			" yet (it was never fetched, or nothing was committed), so there is nothing to base settings on"
	}
	system, err := analyze.DeploySystemPrompt(time.Now(), prompt.Project{Name: p.Name, RepoURL: p.RepoURL,
		DefaultBranch: p.DefaultBranch, Description: p.Description, Context: p.Context})
	if err != nil {
		return none, err.Error()
	}
	res, err := s.llm.Generate(ctx, llm.Request{
		Model:        llm.Lookup(s.catalog(ctx), analyze.Model),
		System:       system,
		SystemPrefix: analyze.CachePrefix(),
		Prompt: analyze.DeployPrompt(analyze.Project{Name: p.Name, RepoURL: p.RepoURL, DefaultBranch: p.DefaultBranch,
			Description: p.Description}, imp, target, dir),
		Effort:    analyze.DeployEffort,
		MaxTokens: analyze.DeployMaxTokens,
		Fallbacks: s.fallbacksEnabled(ctx),
	}, nil)
	if failure := autofillFailure(ctx, res, err, deployAutofillTimeout, analyze.DeployMaxTokens); failure != "" {
		return none, failure
	}
	sug, ok := analyze.ParseDeploy(prompt.StripActions(res.Text))
	if !ok {
		return none, "the model's reply held no settings"
	}
	return sug, ""
}
