package web

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"copperforge/internal/compose"
	"copperforge/internal/gitrepo"
	"copperforge/internal/store"
)

// Project reconcile (issue #178). /projects/{id}/reconcile brings an
// existing project in line with Copperforge, on the import wizard's
// machinery (project_import_wizard.go):
//
//  1. start: the administrator picks the scope (store.ReconcileMinimal or
//     ReconcileFull); the project is locked until the end;
//  2. analysis and question rounds, as for an import, also judging the
//     current container template;
//  3. confirm: the proposed containers become a template proposal (nothing
//     about the live project changes) and the internal Reconcile workflow
//     reworks the repository on a run branch from the dev branch's tip;
//  4. import_verify tests each candidate with the proposed containers in a
//     trial deployment to dev (other containers the run proposes are tried
//     only once the administrator continues with them);
//  5. review: the branch's diff and the container template are accepted or
//     rejected, together or one by one, on the same page. With a dev node
//     both need a passed verification of exactly what is accepted; without
//     one the administrator confirms that it is untested;
//  6. once both are decided the project unlocks.
//
// While it runs, unlessReconciling refuses everything that would move the
// dev or prod branch or change the containers, and syncs are held.

const reconcileMaxNotes = 4000

func reconcileURL(id int64) string { return "/projects/" + itoa64(id) + "/reconcile" }

const reconcileInstructions = `You help an administrator reconcile an existing Copperforge project: an AI coding agent will bring its repository and its containers in line with how Copperforge builds, deploys and runs apps on the administrator's own servers (nodes), then test the result on the dev node. The project may already run in production, so its behaviour and its data must survive. Your instructions and the project's deployment section describe how Copperforge deploys; judge the repository and the current container template against those rules.

The user turn names the scope, which is binding:
- minimal: plan only what running on Copperforge needs: Dockerfile(s), a health endpoint, configuration from the environment, data in volumes, ignore files, documentation of settings. No renames, no moves.
- full: also plan how to reorganize the repository (folders, file names, dead files, duplicated configuration), with the concrete moves in rework.

For this reconcile, "import" below means bringing the project in line. In containers, propose the complete template the project should run as. Start from the current template when there is one: keep its service names, volumes, mount targets and environment values unless one of them is a problem, say in the summary what changes and why, and never drop a volume that holds data. When the current template is already right, return it as it is. Copperforge keeps the current public ports and the PostgreSQL version itself.

You get the repository's file listing, documentation and build files, and possibly the administrator's answers to your earlier questions. ` + importReplyRules

// reconcilePrompt is the analysis's user turn.
func (s *Server) reconcilePrompt(ctx context.Context, p store.Project, mat gitrepo.Imported, imp store.ProjectImport) string {
	var b strings.Builder
	b.WriteString(importMaterial(p, mat, imp))
	if cur := s.currentTemplate(ctx, p.ID); cur != nil {
		fmt.Fprintf(&b, "\nThe project's current container template:\n%s\n", cur.JSON())
	} else {
		b.WriteString("\nThe project has no container template yet.\n")
	}
	if cfg, err := s.store.GetDeployConfig(ctx, p.ID); err == nil && cfg.DevHealthURL != "" {
		fmt.Fprintf(&b, "\nThe current health check of the dev deployment: %s\n", cfg.DevHealthURL)
	}
	fmt.Fprintf(&b, "\nScope: %s\n", imp.Scope)
	if imp.Notes != "" {
		fmt.Fprintf(&b, "\nThe administrator adds:\n%s\n", imp.Notes)
	}
	b.WriteString("\nThe task: analyze this project for the reconcile and reply with the JSON the schema describes.")
	return b.String()
}

// currentTemplate is the template the project deploys with now (nil = none).
func (s *Server) currentTemplate(ctx context.Context, id int64) *compose.Template {
	cfg, err := s.store.GetDeployConfig(ctx, id)
	if err != nil {
		return nil
	}
	return s.deployer.Template(ctx, id, cfg)
}

// reconcileTemplate is Claude's proposed template with what its reply
// cannot express, or must not change, kept from the current one: public
// host ports, the PostgreSQL version, legacy volume names, networks,
// restart policies, memory limits and per-environment variables. dev and
// prod are the main port's public ports.
func reconcileTemplate(cur *compose.Template, proposed compose.Template, dev, prod int) (compose.Template, error) {
	t, err := applyWizardPorts(proposed, dev, prod)
	if err != nil || cur == nil {
		return t, err
	}
	if cur.Postgres != 0 {
		t.Postgres = cur.Postgres
	}
	legacy := map[string]bool{}
	for _, v := range cur.Volumes {
		legacy[v.Name] = v.Legacy
	}
	for i := range t.Volumes {
		t.Volumes[i].Legacy = legacy[t.Volumes[i].Name]
	}
	used := false
	for i := range t.Services {
		sv := &t.Services[i]
		old, ok := cur.Service(sv.Name)
		if !ok {
			continue
		}
		sv.Restart, sv.MemoryMB, sv.Networks = old.Restart, old.MemoryMB, old.Networks
		used = used || len(old.Networks) > 0
		for _, op := range old.Ports {
			if !op.Public || op.Primary {
				continue
			}
			found := false
			for j := range sv.Ports {
				if p := &sv.Ports[j]; p.Container == op.Container && p.Proto() == op.Proto() && !p.Primary {
					*p, found = op, true
				}
			}
			taken := false // the main port moved to this one
			for _, p := range sv.Ports {
				taken = taken || (p.Container == op.Container && p.Proto() == op.Proto())
			}
			if !found && !taken {
				sv.Ports = append(sv.Ports, op)
			}
		}
		var env []compose.EnvVar
		scoped := map[string]bool{}
		for _, e := range old.Env {
			if e.Scope != "" && e.Scope != compose.ScopeAll {
				scoped[e.Key] = true
			}
		}
		for _, e := range old.Env {
			if scoped[e.Key] {
				env = append(env, e)
			}
		}
		for _, e := range sv.Env {
			if !scoped[e.Key] {
				env = append(env, e)
			}
		}
		sv.Env = env
	}
	if used {
		t.Networks = cur.Networks
	}
	return compose.Clean(t)
}

// reconcileView is the reconcile page.
type reconcileView struct {
	importView
	Last bool // Import is the project's finished reconcile, shown below the start form
	Idle bool // no reconcile is unfinished: show the start form

	DevNode    string // its name ("" = none: nothing can be tested)
	DevProblem string // why the dev node cannot be used
	Blocker    int64  // an active run of the project that keeps the reconcile's waiting
	Proposal   *proposalView
	Suggested  *proposalView // other containers the run proposed, for Continue to adopt

	// Review.
	Diff     gitrepo.CommitDiff // the run branch's changes without run records
	Code     string             // the parts' states (store.Part*)
	Template string
	Blocked  string // why nothing can be accepted ("" = it can)
	Untested bool   // no dev node: accepting needs the untested confirmation
}

// Both reports whether both parts are open, so they can be accepted
// together.
func (v reconcileView) Both() bool {
	return v.Code == store.PartOpen && v.Template == store.PartOpen
}

// Nothing reports whether the reconcile found nothing to change.
func (v reconcileView) Nothing() bool {
	return v.Code == store.PartNone && v.Template == store.PartNone
}

// reconcileDev says whether a project's dev node can test a reconcile:
// its name ("" = the project has none) and why it cannot be used now.
func (s *Server) reconcileDev(ctx context.Context, p store.Project, cfg store.DeployConfig) (name, problem string) {
	if cfg.Target != store.TargetNode || cfg.DevNodeID == 0 {
		return "", ""
	}
	name = "dev"
	if n, err := s.store.GetNode(ctx, cfg.DevNodeID); err == nil {
		name = n.Name
	}
	if !s.deploymentsOn(ctx, cfg) {
		return name, "deployments are turned off (Settings, or the project's Deploy tab)"
	}
	if cfg.DevOff {
		return name, "the dev app is turned off (turn it on from the project's Deploy tab)"
	}
	return name, ""
}

// reconcileParts settles the two parts' states: the stored decision, or
// none when there is nothing to decide. diff is the run branch against the
// commit the reconcile started from, without run records.
func (s *Server) reconcileParts(p store.Project, imp store.ProjectImport) (code, template string, diff gitrepo.CommitDiff, err error) {
	code, template = imp.CodeState, imp.TemplateState
	if template == store.PartOpen && imp.ProposalID == 0 {
		template = store.PartNone
	}
	tip, err := s.repos.Manager().DefaultTip(p.ID, gitrepo.RunBranch(imp.RunID))
	if err != nil {
		return code, template, diff, err
	}
	if tip != "" && imp.BaseCommit != "" {
		if diff, err = s.repos.Manager().BranchDiff(p.ID, imp.BaseCommit, tip); err != nil {
			return code, template, diff, err
		}
		kept := diff.Files[:0]
		for _, f := range diff.Files {
			if !f.Records() {
				kept = append(kept, f)
			}
		}
		diff.Files = kept
	}
	if code == store.PartOpen && len(diff.Files) == 0 && diff.Omitted == 0 {
		code = store.PartNone
	}
	return code, template, diff, nil
}

// reconcileGate says why a reconcile's result cannot be accepted ("" = it
// can), and whether it is untested because the project has no dev node.
// With a dev node, the run's newest verification must have passed for
// exactly this commit and this template proposal.
func (s *Server) reconcileGate(ctx context.Context, p store.Project, imp store.ProjectImport) (blocked string, untested bool) {
	tip, err := s.repos.Manager().DefaultTip(p.ID, p.DefaultBranch)
	if err != nil {
		return "the repository could not be read", false
	}
	if tip != imp.DevTip {
		return p.DefaultBranch + " changed since the rework started, so the result was not tested together with it; discard this reconcile and start a new one", false
	}
	cfg, err := s.store.GetDeployConfig(ctx, p.ID)
	if err != nil {
		return "the deployment settings could not be loaded", false
	}
	if name, _ := s.reconcileDev(ctx, p, cfg); name == "" {
		run, err := s.store.GetRun(ctx, imp.RunID)
		switch {
		case err != nil:
			return "the run could not be loaded", true
		case run.Active():
			return "the run is still active", true
		case run.Status != store.RunSucceeded:
			return "the run " + run.Status + "; continue in a new run", true
		}
		return "", true
	}
	v, note := s.importMergeable(ctx, p, imp)
	if note == "" && v.ProposalID != imp.ProposalID {
		note = "the proposed containers changed after the last passing verification; continue in a new run to verify them"
	}
	return note, false
}

func (s *Server) renderReconcile(w http.ResponseWriter, r *http.Request, status int, p store.Project, imp *store.ProjectImport, f formData, flashErr string) {
	v, err := s.reconcileView(r.Context(), p, imp, f)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if flashErr != "" {
		v.PlanErr = flashErr
	}
	s.page(w, r, status, "project_reconcile", "projects", "Reconcile · "+p.Name, v)
}

// reconcileView builds the page; imp is nil for a project that was never
// reconciled (or whose import is finished).
func (s *Server) reconcileView(ctx context.Context, p store.Project, imp *store.ProjectImport, f formData) (reconcileView, error) {
	v := reconcileView{importView: importView{Project: p, Base: reconcileURL(p.ID), Model: importModelName, Form: f}}
	if key, _ := s.APIKey(ctx); key != "" {
		v.CanAnalyze = true
	}
	cfg, err := s.store.GetDeployConfig(ctx, p.ID)
	if err != nil {
		return v, err
	}
	v.DevNode, v.DevProblem = s.reconcileDev(ctx, p, cfg)
	if imp == nil {
		v.Idle = true
		return v, nil
	}
	v.Import, v.Idle, v.Last = *imp, !imp.Locked, !imp.Locked
	v.Analyzing = imp.Phase == store.ImportAnalyzing
	v.Final = imp.Rounds+1 >= importMaxRounds
	if imp.Plan != "" {
		if plan, err := parseImportPlan(imp.Plan); err == nil {
			v.Plan = &plan
		} else {
			v.PlanErr = err.Error()
		}
	}
	if imp.RunID != 0 {
		if run, err := s.store.GetRun(ctx, imp.RunID); err == nil {
			v.Run = &run
			if run.Status == store.RunQueued {
				v.Blocker, _ = s.store.BlockingRun(ctx, run.ID)
			}
		}
	}
	list, err := s.store.ImportVerifications(ctx, p.ID, 50)
	if err != nil {
		return v, err
	}
	for _, x := range list { // older ones belong to earlier reconciles
		if !x.CreatedAt.Before(imp.CreatedAt) {
			v.Verifications = append(v.Verifications, x)
		}
	}
	switch imp.Phase {
	case store.ImportReady:
		s.reconcileDefaults(&v, p, cfg)
		if v.Plan == nil || v.Plan.Containers == nil {
			break
		}
		dev, _ := strconv.Atoi(v.Form.Get("dev_port"))
		prod, _ := strconv.Atoi(v.Form.Get("prod_port"))
		t, err := reconcileTemplate(s.currentTemplate(ctx, p.ID), v.Plan.Containers.Template, dev, prod)
		if err != nil {
			v.TemplateErr = err.Error()
			break
		}
		if v.Proposal, err = s.reconcileProposal(ctx, p, store.TemplateProposal{Spec: t, Status: store.ProposalPending}); err != nil {
			return v, err
		}
		v.Services, v.Postgres = describeTemplate(t), t.Postgres
	case store.ImportReview:
		if imp.ProposalID != 0 {
			pr, err := s.store.GetTemplateProposal(ctx, p.ID, imp.ProposalID)
			if err != nil {
				return v, err
			}
			if v.Proposal, err = s.reconcileProposal(ctx, p, pr); err != nil {
				return v, err
			}
		}
		if pr, err := s.store.ReconcileRunProposal(ctx, *imp); err == nil && imp.TemplateState == store.PartOpen {
			if v.Suggested, err = s.reconcileProposal(ctx, p, pr); err != nil {
				return v, err
			}
		}
		if v.Code, v.Template, v.Diff, err = s.reconcileParts(p, *imp); err != nil {
			v.Blocked = "the run branch could not be read: " + err.Error()
			break
		}
		v.Blocked, v.Untested = s.reconcileGate(ctx, p, *imp)
	}
	return v, nil
}

// reconcileProposal is a template proposal with its diff against the
// project's template.
func (s *Server) reconcileProposal(ctx context.Context, p store.Project, pr store.TemplateProposal) (*proposalView, error) {
	t, err := s.loadDockerTab(ctx, p, "", nil, "")
	if err != nil {
		return nil, err
	}
	v := s.proposalView(t, pr)
	return &v, nil
}

// reconcileDefaults fills an untouched confirm form.
func (s *Server) reconcileDefaults(v *reconcileView, p store.Project, cfg store.DeployConfig) {
	if v.Form.Values == nil {
		v.Form.Values = url.Values{}
	}
	f := v.Form
	if _, touched := f.Values["containers"]; touched {
		return
	}
	f.Values.Set("containers", "keep")
	if v.Plan != nil {
		if v.Plan.Containers != nil {
			f.Values.Set("containers", "proposal")
		}
		f.Values.Set("test_command", v.Plan.TestCommand)
		f.Values.Set("health_path", v.Plan.HealthPath)
	}
	// The health check the project already has stays the bar.
	if u, err := url.Parse(cfg.DevHealthURL); err == nil && cfg.DevHealthURL != "" {
		f.Values.Set("health_path", cmp.Or(u.RequestURI(), "/"))
	}
	if port := cfg.PortFor(store.EnvProd); port > 0 {
		f.Values.Set("prod_port", strconv.Itoa(port))
	}
	if port := cfg.PortFor(store.EnvDev); port > 0 {
		f.Values.Set("dev_port", strconv.Itoa(port))
	}
}

func (s *Server) handleReconcilePage(w http.ResponseWriter, r *http.Request) {
	p, ok := s.loadProject(w, r)
	if !ok {
		return
	}
	f := formData{Values: url.Values{}, Errors: formErrors{}}
	imp, err := s.store.GetImport(r.Context(), p.ID)
	switch {
	case errors.Is(err, store.ErrNotFound):
		s.renderReconcile(w, r, http.StatusOK, p, nil, f, "")
	case err != nil:
		s.serverError(w, r, err)
	case !imp.Reconcile() && imp.Locked:
		s.redirect(w, r, importURL(p.ID))
	case !imp.Reconcile():
		s.renderReconcile(w, r, http.StatusOK, p, nil, f, "")
	default:
		imp = s.importState(r.Context(), imp)
		s.renderReconcile(w, r, http.StatusOK, p, &imp, f, "")
	}
}

// handleReconcileBegin locks the project and starts the first analysis.
func (s *Server) handleReconcileBegin(w http.ResponseWriter, r *http.Request) {
	p, ok := s.loadProject(w, r)
	if !ok || !s.confirmed(w, r, "Reconciling") {
		return
	}
	ctx := r.Context()
	f := newForm(r)
	fail := func(msg string) {
		s.setFlash(w, r, "error", msg)
		s.redirect(w, r, reconcileURL(p.ID))
	}
	if key, _ := s.APIKey(ctx); key == "" {
		fail("No Anthropic API key is set: add one on the Settings page.")
		return
	}
	if tip, err := s.repos.Manager().DefaultTip(p.ID, p.DefaultBranch); err != nil || tip == "" {
		fail("The project's repository has no commits on " + p.DefaultBranch + " yet, so there is nothing to reconcile.")
		return
	}
	// Claimed first, so a double submit starts one analysis.
	if _, busy := s.imports.m.LoadOrStore(p.ID, struct{}{}); busy {
		fail("An analysis of this project is still ending; try again in a moment.")
		return
	}
	err := s.store.StartReconcile(ctx, p.ID, f.Get("scope"), clipRunes(strings.TrimSpace(f.Get("notes")), reconcileMaxNotes))
	if err != nil {
		s.imports.m.Delete(p.ID)
		if errors.Is(err, store.ErrConflict) {
			s.redirect(w, r, reconcileURL(p.ID))
			return
		}
		s.serverError(w, r, err)
		return
	}
	_ = s.store.AddProjectEvent(ctx, p.ID, "info", "project.reconcile_started", "Reconcile started: other runs, merges, uploads, container changes, syncs and promotion are held until it ends")
	s.startImportAnalysis(p.ID)
	s.redirect(w, r, reconcileURL(p.ID))
}

// handleReconcileStart confirms the plan and queues the Reconcile run.
func (s *Server) handleReconcileStart(w http.ResponseWriter, r *http.Request) {
	p, imp, ok := s.loadImport(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	plan, err := parseImportPlan(imp.Plan)
	if imp.Phase != store.ImportReady || err != nil {
		s.redirect(w, r, reconcileURL(p.ID))
		return
	}
	cfg, err := s.store.GetDeployConfig(ctx, p.ID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	f := newForm(r)
	if f.Values.Get("confirm") != "yes" {
		f.Errors["confirm"] = "Confirm the plan."
	}
	dev, problem := s.reconcileDev(ctx, p, cfg)
	if problem != "" {
		f.Errors["dev"] = "The project has the dev node " + dev + ", so the result must be tested there, but " + problem + "."
	}
	// Runs that were active before the lock could still merge into dev.
	work, err := s.store.ProjectActiveWork(ctx, p.ID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	for _, a := range work {
		if a.RunStatus != store.RunQueued {
			f.Errors["run"] = fmt.Sprintf("Run #%d of %s is still %s: let it finish, decide its approval or cancel it first.", a.RunID, a.WorkflowName, strings.ReplaceAll(a.RunStatus, "_", " "))
			break
		}
	}
	imp.TestCommand = strings.TrimSpace(strings.ReplaceAll(f.Get("test_command"), "\r\n", "\n"))
	if len(imp.TestCommand) > importMaxTestCommand {
		f.Errors["test_command"] = fmt.Sprintf("At most %d characters.", importMaxTestCommand)
	} else if imp.TestCommand != "" && dev != "" && !cfg.TestContainers {
		f.Errors["test_command"] = "The tests run in a test container: allow test containers on the project's Deploy tab, or clear the test command."
	}

	cur := s.currentTemplate(ctx, p.ID)
	tmpl, propose := compose.Template{}, false
	if cur != nil {
		tmpl = *cur
	}
	switch f.Get("containers") {
	case "keep":
		if cur == nil && dev != "" {
			f.Errors["containers"] = "The project has no containers to keep, so nothing could be deployed for the test."
		}
	case "proposal":
		devPort := f.number("dev_port", "Dev port", 1, 65535)
		prodPort := f.number("prod_port", "Prod port", 1, 65535)
		if plan.Containers == nil {
			f.Errors["containers"] = "Claude proposed no usable containers."
		}
		if f.Errors.any() {
			break
		}
		t, err := reconcileTemplate(cur, plan.Containers.Template, int(devPort), int(prodPort))
		if err != nil {
			f.Errors["containers"] = err.Error()
			break
		}
		tmpl, propose = t, cur == nil || cur.JSON() != t.JSON()
		var ae *store.NodeAssignError
		if err := s.store.CheckDeployNodes(ctx, p.Name, store.TemplateConfig(cfg, t)); errors.As(err, &ae) {
			field := "containers"
			switch ae.Field {
			case "static_port":
				field = "prod_port"
			case "dev_port":
				field = "dev_port"
			}
			f.Errors[field] = ae.Msg
		} else if err != nil {
			s.serverError(w, r, err)
			return
		}
	default:
		f.Errors["containers"] = "Choose the containers."
	}
	health := strings.TrimSpace(f.Get("health_path"))
	imp.HealthURL = ""
	switch {
	case health != "" && !healthPathRe.MatchString(health):
		f.Errors["health_path"] = "A path starting with /, e.g. /healthz."
	case health != "" && dev != "":
		if imp.HealthURL = s.reconcileHealthURL(ctx, cfg, store.TemplateConfig(cfg, tmpl), health); imp.HealthURL == "" {
			f.Errors["health_path"] = "The dev node's address is not known, so its health check cannot be set: clear the path, or reconnect the node first."
		}
	}
	if f.Errors.any() {
		s.renderReconcile(w, r, http.StatusUnprocessableEntity, p, &imp, f, "")
		return
	}
	base, err := s.repos.Manager().DefaultTip(p.ID, p.DefaultBranch)
	if err != nil || base == "" {
		s.renderReconcile(w, r, http.StatusUnprocessableEntity, p, &imp, f, "The repository could not be read.")
		return
	}
	if moved, err := s.store.ClaimImportRework(ctx, p.ID, store.ImportReady); err != nil {
		s.serverError(w, r, err)
		return
	} else if !moved {
		s.redirect(w, r, reconcileURL(p.ID))
		return
	}
	imp.BaseCommit, imp.DevTip = base, base
	back := imp // ready again when the run cannot start
	if propose {
		imp.ProposalID, err = s.store.CreateTemplateProposal(ctx, store.TemplateProposal{ProjectID: p.ID, Source: store.ProposalFromReconcile, Summary: plan.Containers.Summary, Spec: tmpl})
	}
	if err == nil {
		err = s.queueReconcile(ctx, p, &imp, plan, tmpl, base, "")
	}
	if err != nil {
		if imp.ProposalID != 0 {
			_ = s.store.DecideTemplateProposal(ctx, p.ID, imp.ProposalID, store.ProposalRejected)
		}
		_ = s.store.SaveImport(ctx, back)
		s.setFlash(w, r, "error", "The reconcile could not start: "+err.Error())
		s.redirect(w, r, reconcileURL(p.ID))
		return
	}
	s.setFlash(w, r, "ok", "The rework has started on its own branch; nothing reaches "+p.DefaultBranch+" until you accept it.")
	s.redirect(w, r, reconcileURL(p.ID))
}

// reconcileHealthURL is the trial deployments' health check: path on the
// host the project's dev health check uses, or on the dev node's address
// with the trial's port ("" = the address is not known).
func (s *Server) reconcileHealthURL(ctx context.Context, cfg, trial store.DeployConfig, path string) string {
	n, err := s.store.GetNode(ctx, cfg.DevNodeID)
	if err != nil {
		return ""
	}
	if u, err := url.Parse(cfg.DevHealthURL); err == nil && u.Host != "" && u.Hostname() != n.EnrollIP {
		return u.Scheme + "://" + u.Host + path // a tunnel's hostname
	}
	if net.ParseIP(n.EnrollIP) == nil {
		return ""
	}
	return "http://" + net.JoinHostPort(n.EnrollIP, strconv.Itoa(trial.PortFor(store.EnvDev))) + path
}

// queueReconcile queues a Reconcile run from repoBase and saves imp as
// being reworked by it. The phase must have been claimed. The row is saved
// before the engine is woken, so the run finds itself in it.
func (s *Server) queueReconcile(ctx context.Context, p store.Project, imp *store.ProjectImport, plan importPlan, tmpl compose.Template, repoBase, report string) error {
	wf, _, _, err := s.ensureInternal(ctx, p.ID, store.GlobalReconcile, true)
	if err != nil {
		return err
	}
	scope := "Minimal: change only what running on Copperforge needs."
	if imp.Scope == store.ReconcileFull {
		scope = "Full restructure: also reorganize the repository as planned."
	}
	input := importSpec(p, *imp, plan, tmpl) + "\n\n## Scope\n\n" + scope
	if imp.Notes != "" {
		input += "\n\nThe administrator adds:\n\n" + imp.Notes
	}
	if report != "" {
		input += "\n\n## Previous run\n\nThis run continues the previous Reconcile run's work (its branch is where you start). Its report:\n\n" + report
	}
	id, err := s.store.CreateReconcileRun(ctx, wf.ID, input, repoBase)
	if err != nil {
		return err
	}
	imp.RunID, imp.Phase = id, store.ImportRework
	if err := s.store.SaveImport(ctx, *imp); err != nil {
		return err
	}
	s.runQueued(ctx, id, wf, store.TriggerReconcile)
	return nil
}

// handleReconcileContinue starts another run from the last run's branch,
// while nothing is decided yet.
func (s *Server) handleReconcileContinue(w http.ResponseWriter, r *http.Request) {
	p, imp, ok := s.loadImport(w, r)
	if !ok || !s.confirmed(w, r, "Continuing the reconcile") {
		return
	}
	ctx := r.Context()
	imp = s.importState(ctx, imp)
	plan, err := parseImportPlan(imp.Plan)
	if err != nil || imp.Phase != store.ImportReview || imp.CodeState != store.PartOpen || imp.TemplateState != store.PartOpen {
		s.redirect(w, r, reconcileURL(p.ID))
		return
	}
	// Containers the run proposed are tried only when the administrator
	// picks them here (issue #143: agents' proposals need approval).
	prev := imp.ProposalID
	if adopt := r.PostFormValue("adopt"); adopt != "" {
		pr, err := s.store.ReconcileRunProposal(ctx, imp)
		if err != nil || itoa64(pr.ID) != adopt || pr.SpecError != "" {
			s.setFlash(w, r, "error", "Those containers are no longer the run's newest proposal: look at the page again.")
			s.redirect(w, r, reconcileURL(p.ID))
			return
		}
		cfg, err := s.store.GetDeployConfig(ctx, p.ID)
		if err == nil {
			err = s.store.CheckDeployNodes(ctx, p.Name, store.TemplateConfig(cfg, pr.Spec))
		}
		if err != nil {
			s.setFlash(w, r, "error", "The proposed containers cannot be used: "+err.Error())
			s.redirect(w, r, reconcileURL(p.ID))
			return
		}
		imp.ProposalID = pr.ID
	}
	var tmpl compose.Template
	if pr, err := s.store.GetTemplateProposal(ctx, p.ID, imp.ProposalID); err == nil && pr.SpecError == "" {
		tmpl = pr.Spec
	} else if t, ok := s.store.ReconcileTemplate(ctx, p.ID); ok {
		tmpl = t
	} else if cur := s.currentTemplate(ctx, p.ID); cur != nil {
		tmpl = *cur
	}
	base := imp.BaseCommit
	if tip, err := s.repos.Manager().DefaultTip(p.ID, gitrepo.RunBranch(imp.RunID)); err == nil && tip != "" {
		base = tip
	} else if run, err := s.store.GetRun(ctx, imp.RunID); err == nil && run.RepoBase != "" {
		base = run.RepoBase
	}
	if moved, err := s.store.ClaimImportRework(ctx, p.ID, store.ImportReview); err != nil || !moved {
		s.redirect(w, r, reconcileURL(p.ID)) // a double submit
		return
	}
	back := imp
	back.ProposalID = prev
	report := s.importReport(ctx, imp.RunID)
	if note := strings.TrimSpace(newForm(r).Get("note")); note != "" {
		report += "\n\nThe administrator adds: " + clipRunes(note, 2000)
	}
	if err := s.queueReconcile(ctx, p, &imp, plan, tmpl, base, report); err != nil {
		_ = s.store.SaveImport(ctx, back)
		s.setFlash(w, r, "error", "The reconcile could not continue: "+err.Error())
		s.redirect(w, r, reconcileURL(p.ID))
		return
	}
	if prev != 0 && prev != imp.ProposalID {
		_ = s.store.DecideTemplateProposal(ctx, p.ID, prev, store.ProposalRejected) // replaced
	}
	s.setFlash(w, r, "ok", "The reconcile continues in a new run.")
	s.redirect(w, r, reconcileURL(p.ID))
}

// handleReconcileDecide accepts or rejects a reconcile's code, its
// container template or both (form: part, confirm, untested).
func (s *Server) handleReconcileDecide(w http.ResponseWriter, r *http.Request) {
	p, _, ok := s.loadImport(w, r)
	if !ok || !s.confirmed(w, r, "Deciding a reconcile") {
		return
	}
	ctx := r.Context()
	accept, part := r.PathValue("action") == "accept", r.PostFormValue("part")
	if (part != "code" && part != "template" && part != "both") || (!accept && r.PathValue("action") != "reject") {
		s.errorPage(w, r, http.StatusBadRequest, "Choose the changes, the containers or both.")
		return
	}
	done := func(kind, msg string) {
		s.setFlash(w, r, kind, msg)
		s.redirect(w, r, reconcileURL(p.ID))
	}
	if _, busy := s.imports.m.LoadOrStore(p.ID, struct{}{}); busy {
		done("warn", "The reconcile is busy; try again in a moment.")
		return
	}
	defer s.imports.m.Delete(p.ID)
	imp, err := s.store.GetImport(ctx, p.ID)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	imp = s.importState(ctx, imp)
	if imp.Phase != store.ImportReview {
		s.redirect(w, r, reconcileURL(p.ID))
		return
	}
	code, template, _, err := s.reconcileParts(p, imp)
	if err != nil {
		done("error", "The run branch could not be read: "+err.Error())
		return
	}
	doCode := part != "template" && code == store.PartOpen
	doTemplate := part != "code" && template == store.PartOpen
	if !doCode && !doTemplate {
		done("warn", "That was already decided.")
		return
	}
	imp.CodeState, imp.TemplateState = code, template
	if !accept {
		if doCode {
			imp.CodeState = store.PartRejected
		}
		if doTemplate {
			if err := s.store.DecideTemplateProposal(ctx, p.ID, imp.ProposalID, store.ProposalRejected); err != nil && !errors.Is(err, store.ErrConflict) {
				s.storeError(w, r, err)
				return
			}
			imp.TemplateState = store.PartRejected
		}
		if err := s.settleReconcile(ctx, p, &imp); err != nil {
			s.serverError(w, r, err)
			return
		}
		done("ok", "Rejected."+reconcileLeft(imp))
		return
	}

	blocked, untested := s.reconcileGate(ctx, p, imp)
	if blocked != "" {
		done("error", "Not accepted: "+blocked+".")
		return
	}
	if untested && r.PostFormValue("untested") != "yes" {
		done("error", "Not accepted: the project has no dev node, so confirm that the result is untested.")
		return
	}
	var notes []string
	branch := gitrepo.RunBranch(imp.RunID)
	merged := false
	if doCode {
		res, err := s.repos.MergeBranch(ctx, p.ID, branch, "")
		switch {
		case errors.Is(err, gitrepo.ErrAlreadyMerged):
		case errors.Is(err, gitrepo.ErrBranchNotFound): // its save failed, or someone deleted it
			done("error", "Not accepted: "+branch+" does not exist, so there are no changes to merge. See the run page for why it was not saved.")
			return
		case errors.Is(err, gitrepo.ErrBusy):
			done("warn", "The repository is busy; try again in a moment.")
			return
		case err != nil:
			done("error", "Merging "+branch+" failed: "+err.Error())
			return
		default:
			imp.MergeCommit, merged = res.Commit, true
		}
		imp.CodeState = store.PartAccepted
		notes = append(notes, "Merged the changes into "+p.DefaultBranch+".")
		if err := s.saveDevTip(ctx, p, &imp); err != nil {
			s.serverError(w, r, err)
			return
		}
	}
	// The template is saved after the merge, so the dev deployment it
	// starts runs the new code with the new containers.
	redeployed, failed := false, ""
	if doTemplate {
		before := imp.DevTip
		pr, err := s.store.GetTemplateProposal(ctx, p.ID, imp.ProposalID)
		if err == nil && pr.SpecError != "" {
			err = errors.New(pr.SpecError)
		}
		note := ""
		if err == nil {
			_, note, err = s.saveTemplate(ctx, p, pr.Spec, fmt.Sprintf("accepted proposal #%d of the reconcile", pr.ID))
		}
		if err != nil {
			f := formData{Values: url.Values{}, Errors: formErrors{}}
			failed = err.Error()
			if templateProblems(err, f) {
				failed = f.Errors["template"]
			}
		} else {
			if err := s.store.DecideTemplateProposal(ctx, p.ID, pr.ID, store.ProposalAccepted); err != nil && !errors.Is(err, store.ErrConflict) {
				s.log.Error("reconcile: accept proposal", "project", p.ID, "err", err)
			}
			imp.TemplateState = store.PartAccepted
			notes = append(notes, "Saved the container template.", note)
			if err := s.saveDevTip(ctx, p, &imp); err != nil {
				s.serverError(w, r, err)
				return
			}
			redeployed = imp.DevTip != before // the compose files were committed: afterMerge ran
		}
	}
	if merged && !redeployed {
		if note := s.afterMerge(ctx, p.ID, branch, branch); note != "" {
			notes = append(notes, note)
		}
	}
	_ = s.store.AddProjectEvent(ctx, p.ID, "info", "project.reconcile_accepted", "Reconcile: "+strings.Join(notes, " "))
	if err := s.settleReconcile(ctx, p, &imp); err != nil {
		s.serverError(w, r, err)
		return
	}
	if failed != "" {
		done("error", strings.TrimSpace(strings.Join(notes, " ")+" The containers were not accepted: "+failed))
		return
	}
	done("ok", strings.Join(notes, " ")+reconcileLeft(imp))
}

// reconcileLeft says what is left after a decision.
func reconcileLeft(imp store.ProjectImport) string {
	switch {
	case !imp.Locked:
		return " The reconcile is finished and the project is unlocked."
	case imp.CodeState == store.PartOpen:
		return " Decide the repository changes next."
	}
	return " Decide the containers next."
}

// saveDevTip saves imp with the dev branch where accepting a part left it,
// so the other part is not refused for it.
func (s *Server) saveDevTip(ctx context.Context, p store.Project, imp *store.ProjectImport) error {
	tip, err := s.repos.Manager().DefaultTip(p.ID, p.DefaultBranch)
	if err != nil {
		return err
	}
	imp.DevTip = tip
	return s.store.SaveImport(context.WithoutCancel(ctx), *imp)
}

// settleReconcile saves the parts' states and, once both are decided,
// ends the reconcile: the project unlocks, waiting runs start, held pushes
// are pulled, and the dev node goes back to the dev branch when a trial
// ran there and nothing was accepted.
func (s *Server) settleReconcile(ctx context.Context, p store.Project, imp *store.ProjectImport) error {
	ctx = context.WithoutCancel(ctx)
	end := imp.CodeState != store.PartOpen && imp.TemplateState != store.PartOpen
	if end {
		imp.Phase, imp.Locked = store.ImportDone, false
	}
	if err := s.store.SaveImport(ctx, *imp); err != nil || !end {
		return err
	}
	_ = s.store.AddProjectEvent(ctx, p.ID, "info", "project.reconcile_finished",
		fmt.Sprintf("Reconcile finished (repository changes: %s, containers: %s); the project is unlocked", imp.CodeState, imp.TemplateState))
	s.engine.Notify() // held runs may start now
	cfg, err := s.store.GetDeployConfig(ctx, p.ID)
	if err != nil {
		return nil
	}
	changed := imp.CodeState == store.PartAccepted || imp.TemplateState == store.PartAccepted
	if trial, err := s.store.OnTrial(ctx, *imp, p.DefaultBranch); !changed && (trial || err != nil) {
		if _, err := s.devDeploy(ctx, p.ID, false); err != nil && !errors.Is(err, store.ErrConflict) && !errors.Is(err, errDeployNodeUnset) {
			_ = s.store.AddProjectEvent(ctx, p.ID, "warn", "deploy.dev_failed", "The dev node still runs the reconcile's trial; redeploying "+p.DefaultBranch+" could not start: "+err.Error())
		}
	}
	s.syncHeld(ctx, p, cfg, changed)
	return nil
}

// handleReconcileDiscard ends a reconcile at any point: what was not
// accepted is rejected and its run canceled.
func (s *Server) handleReconcileDiscard(w http.ResponseWriter, r *http.Request) {
	p, imp, ok := s.loadImport(w, r)
	if !ok || !s.confirmed(w, r, "Discarding the reconcile") {
		return
	}
	ctx := r.Context()
	if !imp.Locked {
		s.redirect(w, r, reconcileURL(p.ID))
		return
	}
	if imp.Phase == store.ImportReview {
		if code, template, _, err := s.reconcileParts(p, imp); err == nil {
			imp.CodeState, imp.TemplateState = code, template
		}
	}
	if imp.ProposalID != 0 && imp.TemplateState == store.PartOpen {
		_ = s.store.DecideTemplateProposal(ctx, p.ID, imp.ProposalID, store.ProposalRejected)
	}
	for _, st := range []*string{&imp.CodeState, &imp.TemplateState} {
		if *st == store.PartOpen {
			*st = store.PartRejected
		}
	}
	// The run goes first, so it starts no other trial; one it just started
	// is followed by the dev branch's deployment (settleReconcile, and
	// importVerify when it finds the reconcile gone).
	if run, err := s.store.GetRun(ctx, imp.RunID); err == nil && run.Active() {
		_, _ = s.engine.Cancel(context.WithoutCancel(ctx), run.ID)
	}
	if err := s.settleReconcile(ctx, p, &imp); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.setFlash(w, r, "ok", "The reconcile is finished; the project is unlocked.")
	s.redirect(w, r, reconcileURL(p.ID))
}

// unlessReconciling refuses a project route while the project is being
// reconciled (issue #178): the result is tested against the dev branch and
// containers as they were.
func (s *Server) unlessReconciling(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if id, ok := pathID(r, "id"); ok && s.store.ReconcileLocked(r.Context(), id) {
			s.setFlash(w, r, "error", "The project is being reconciled: accept or discard the result first.")
			s.redirect(w, r, reconcileURL(id))
			return
		}
		h(w, r)
	}
}
