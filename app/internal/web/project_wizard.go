package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"copperforge/internal/analyze"
	"copperforge/internal/cloudflare"
	"copperforge/internal/compose"
	"copperforge/internal/deploy"
	"copperforge/internal/llm"
	"copperforge/internal/prompt"
	"copperforge/internal/store"
)

// New-project wizard (issue #125): the administrator fills in the required
// fields (name, description) and the deployment details (nodes, dev and
// prod ports, optional tunnel hostnames; issue #147), Claude Sonnet works
// out the project's requirements, recommends the containers it should run
// with and asks the decisions it needs as dynamic form fields, and
// "Confirm and Build" creates the project
// and starts its Initial build workflow (Claude Opus through the built-in
// app builder profile), which commits and merges the first version; the
// usual after-merge path deploys it to the dev node. The setup page then
// follows the build and the dev deployment and offers to give portal users
// access. The plain form stays at /projects/new/basic.
//
// The fields are the administrator's own text, so they are not treated as
// untrusted; the model's reply is still parsed strictly (also when it comes
// back from the form's hidden field). The ports, nodes, hostnames and
// whether deployments are on come only from the administrator's fields;
// the containers are Claude's recommendation only when the administrator
// picks it (project_wizard_deploy.go).

const (
	planModel     = "claude-sonnet-5-5"
	planEffort    = "medium"
	planMaxTokens = 16000            // the reply carries a container template
	planTimeout   = 50 * time.Second // under common proxies' 60s read timeout

	planMaxQuestions    = 5
	planMaxRequirements = 15
	planMaxRequirement  = 300
	planMaxSummary      = 1000
	planMaxJSON         = 64 << 10
	planOther           = "__other" // the "Other" choice of a choice question
)

const planInstructions = `You help an administrator start a new software project in Copperforge, which will build its first version with an AI coding agent and deploy it to the administrator's own servers. You get the project's name, description and public ports, and possibly the administrator's answers to your earlier questions.

Work out what the first version needs, then reply only with JSON matching the given schema:
- summary: two or three plain sentences describing the app the first version will be.
- requirements: the concrete requirements of the first version, one short sentence each, most important first, at most 15: features, pages or endpoints, data it keeps, and constraints from the containers you recommend. Take the administrator's answers into account.
- questions: the decisions only the administrator can make that the first version genuinely depends on and that the description and answers leave open, most important first, at most 5. Leave it empty when nothing important is open. Do not ask again what was already answered, and do not ask about things a sensible default settles (say which default you assume in a requirement instead). Never ask for passwords, tokens, keys or other secrets.

Each question has: label (one short plain question, under 150 characters), type ("choice" to pick one of 2 to 8 short options, the usual and best kind; "yesno" for a yes or no decision; "text" for a short answer; "textarea" for a longer one), help (a short hint or the recommended option and why, or an empty string), options (the choices for "choice", recommended first, otherwise an empty list) and required (true only when the build cannot sensibly start without the answer). The form always adds an "Other" answer to choice questions.

- containers: the containers that best fit the first version, which the administrator reviews before anything is created: summary (one to three sentences on why these containers) and template (the complete container template; every field is required, so give empty strings, empty lists, 0 or false for what a service does not use). Keep it as simple as the app allows:
  - A site with no server-side code: exactly one service {"name":"web","preset":"static","source":"image","image":"` + compose.StaticImage + `","ports":[{"container":80,"public":true,"primary":true}],"mounts":[{"kind":"repo","source":".","target":"/usr/share/nginx/html","read_only":true}]} (Copperforge fills in its nginx configuration).
  - An app with server-side code: one service named "app", preset "app", source "build" (context ".", dockerfile "Dockerfile": the coding agent writes it), one public primary port (the port the app listens on inside its container, e.g. 8080), env_file true, and a volume (declared in volumes) mounted at /data when it keeps files.
  - Add a managed PostgreSQL database (postgres: the recommended version given in the user turn; 0 = none) only when the app needs a relational database; mark the services that use it with database true (they get DATABASE_URL and the PG* variables). Add other services (for example image redis:8-alpine with its data in a volume) only when the requirements need them; they stay private on the project's network.
  - Exactly one port in the whole template is public: the app's main port. Copperforge publishes it on the administrator's ports; never publish others. Secrets never go in env: the app reads them from the app directory's .env (env_file).`

// planSchema is the planner's structured output schema; limits are
// enforced by parsePlan.
var planSchema = map[string]any{
	"type":                 "object",
	"additionalProperties": false,
	"required":             []string{"summary", "requirements", "questions", "containers"},
	"properties": map[string]any{
		"summary":      map[string]any{"type": "string"},
		"requirements": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
		"questions":    interpretSchema["properties"].(map[string]any)["questions"],
		"containers": map[string]any{
			"type": "object", "additionalProperties": false, "required": []string{"summary", "template"},
			"properties": map[string]any{"summary": map[string]any{"type": "string"}, "template": wizardTemplateSchema()},
		},
	},
}

// projectPlan is the planner's validated reply. It travels through the
// wizard form as JSON (Raw) and is parsed again when the form comes back.
type projectPlan struct {
	Summary      string                `json:"summary"`
	Requirements []string              `json:"requirements"`
	Questions    []store.QuestionField `json:"questions"`
	// Containers is Claude's recommended container template (issue #147);
	// nil when the reply had none or it was not usable (ContainersErr).
	Containers    *planContainers `json:"containers,omitempty"`
	ContainersErr string          `json:"-"`
}

// parsePlan validates a planner reply strictly, like parseInterpretation.
func parsePlan(text string) (projectPlan, error) {
	var out projectPlan
	if len(text) > planMaxJSON {
		return out, errors.New("the plan is too long")
	}
	dec := json.NewDecoder(strings.NewReader(strings.TrimSpace(text)))
	dec.DisallowUnknownFields()
	var rep struct {
		Summary      string            `json:"summary"`
		Requirements []string          `json:"requirements"`
		Questions    []json.RawMessage `json:"questions"`
		Containers   json.RawMessage   `json:"containers"`
		// ContainersErr carries why the recommendation was dropped
		// through the form (raw), so the form can still say so.
		ContainersErr string `json:"containers_error"`
	}
	if err := dec.Decode(&rep); err != nil {
		return out, fmt.Errorf("the plan is not the expected JSON: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return out, errors.New("the plan has data after the JSON object")
	}
	out.Summary = strings.Join(strings.Fields(rep.Summary), " ")
	if out.Summary == "" || len([]rune(out.Summary)) > planMaxSummary {
		return out, errors.New("the plan's summary is empty or too long")
	}
	if len(rep.Requirements) > planMaxRequirements {
		return out, fmt.Errorf("the plan has %d requirements (at most %d)", len(rep.Requirements), planMaxRequirements)
	}
	for _, r := range rep.Requirements {
		r = strings.Join(strings.Fields(r), " ")
		if r == "" || len([]rune(r)) > planMaxRequirement {
			return out, errors.New("the plan has an empty or over-long requirement")
		}
		out.Requirements = append(out.Requirements, r)
	}
	if len(rep.Questions) > planMaxQuestions {
		return out, fmt.Errorf("the plan has %d questions (at most %d)", len(rep.Questions), planMaxQuestions)
	}
	// The questions use the ticket interpreter's field rules (issue #106).
	qs, _ := json.Marshal(map[string]any{"intent": "", "questions": rep.Questions})
	_, fields, err := parseInterpretation(string(qs))
	if err != nil {
		return out, err
	}
	out.Questions = fields
	// An unusable recommendation does not spoil the plan: the presets
	// remain.
	if e := strings.Join(strings.Fields(rep.ContainersErr), " "); e != "" {
		out.ContainersErr = string([]rune(e)[:min(len([]rune(e)), 300)])
	}
	if len(rep.Containers) > 0 && string(rep.Containers) != "null" {
		if c, err := parsePlanContainers(rep.Containers); err != nil {
			out.ContainersErr = err.Error()
		} else {
			out.Containers = c
		}
	}
	return out, nil
}

// raw is the plan as the form's hidden field carries it.
// It has the model's reply shape, so parsePlan reads it back the same way
// (question IDs are assigned again, in the same order).
func (p projectPlan) raw() string {
	type question struct {
		Label    string   `json:"label"`
		Type     string   `json:"type"`
		Help     string   `json:"help"`
		Options  []string `json:"options"`
		Required bool     `json:"required"`
	}
	qs := make([]question, 0, len(p.Questions))
	for _, q := range p.Questions {
		opts := q.Options
		if opts == nil {
			opts = []string{}
		}
		qs = append(qs, question{q.Label, q.Type, q.Help, opts, q.Required})
	}
	reqs := p.Requirements
	if reqs == nil {
		reqs = []string{}
	}
	m := map[string]any{"summary": p.Summary, "requirements": reqs, "questions": qs}
	if p.Containers != nil {
		m["containers"] = p.Containers
	} else if p.ContainersErr != "" {
		m["containers_error"] = p.ContainersErr
	}
	b, _ := json.Marshal(m)
	return string(b)
}

// wizardFields are the wizard's fields.
type wizardFields struct {
	Name, Description string
	Containers        string // containersClaude, containersApp or containersStatic
	DevPort, ProdPort int    // the main public port per environment
	AppPort           int    // the App from Dockerfile preset only
	ProdNode, DevNode int64
	Hosts             []wizardHost // dev, then prod; Sub "" = none
}

// parseWizardFields reads and checks the required fields, adding errors to f.
func parseWizardFields(f formData) wizardFields {
	w := wizardFields{
		Name:        f.text("name", "Name", true, 100),
		Description: f.text("description", "Description", true, 2000),
		Containers:  f.Get("containers"),
	}
	switch w.Containers {
	case containersClaude, containersApp, containersStatic:
	default:
		f.Errors["containers"] = "Choose the containers."
	}
	w.DevPort = int(f.number("dev_port", "Dev port", 1, 65535))
	w.ProdPort = int(f.number("prod_port", "Prod port", 1, 65535))
	if w.Containers == containersApp {
		w.AppPort = int(f.number("app_port", "App port", 1, 65535))
	}
	for _, k := range []string{"prod_node", "dev_node"} {
		v := strings.TrimSpace(f.Values.Get(k))
		if v == "" || v == "0" {
			continue
		}
		id, err := strconv.ParseInt(v, 10, 64)
		if err != nil || id <= 0 {
			f.Errors[k] = "Pick a node."
			continue
		}
		if k == "prod_node" {
			w.ProdNode = id
		} else {
			w.DevNode = id
		}
	}
	w.Hosts = []wizardHost{
		{Env: store.EnvDev, Sub: strings.ToLower(strings.TrimSpace(f.Get("dev_host"))), Zone: f.Get("dev_zone"), Node: w.DevNode},
		{Env: store.EnvProd, Sub: strings.ToLower(strings.TrimSpace(f.Get("prod_host"))), Zone: f.Get("prod_zone"), Node: w.ProdNode},
	}
	return w
}

// wizardView is the wizard page and its form fragment.
type wizardView struct {
	Form      formData
	Plan      *projectPlan
	PlanError string
	CanPlan   bool // an API key is set
	Global    bool // deployments are on for the instance
	ProdNodes []deployNodeOption
	DevNodes  []deployNodeOption
	Fragment  bool   // rendered into the page by htmx (no autofocus)
	Model     string // the planner's display name
	Builder   string // the builder's display name
	Restore   bool   // a fresh form: js/wizard.js refills it from the browser's saved entries (issue #152)

	// Deployment details (issue #147).
	Services    []serviceLine // the chosen containers, with the form's ports
	Postgres    int           // the chosen template's managed database (0 = none)
	TemplateErr string        // why the choice gives no template
	Cloudflare  bool          // an API token is set: hostnames can be entered
	Zones       []string
	ZoneErr     string
	DevTunnel   wizardTunnelState
	ProdTunnel  wizardTunnelState
}

// Presets are the plain container choices next to Claude's.
func (wizardView) Presets() []compose.Preset {
	var out []compose.Preset
	for _, k := range []string{containersApp, containersStatic} {
		p, _ := compose.PresetByKey(k)
		out = append(out, p)
	}
	return out
}

// Answer returns a question's submitted answer (the choice, or planOther).
func (v wizardView) Answer(id string) string { return v.Form.Get(id) }

func (s *Server) wizardView(ctx context.Context, f formData) (wizardView, error) {
	v := wizardView{Form: f, Model: "Claude Sonnet 5.5", Builder: "Claude Opus 5.5"}
	if key, _ := s.APIKey(ctx); key != "" {
		v.CanPlan = true
	}
	var err error
	if v.Global, err = s.store.DeploymentsEnabled(ctx); err != nil {
		return v, err
	}
	if v.ProdNodes, err = s.deployNodeOptions(ctx, store.NodeProd); err != nil {
		return v, err
	}
	if v.DevNodes, err = s.deployNodeOptions(ctx, store.NodeDev); err != nil {
		return v, err
	}
	// Preselect the only usable node of a role.
	for _, pick := range []struct {
		key  string
		opts []deployNodeOption
	}{{"prod_node", v.ProdNodes}, {"dev_node", v.DevNodes}} {
		if _, set := f.Values[pick.key]; set {
			continue
		}
		var usable []int64
		for _, o := range pick.opts {
			if o.Disabled == "" {
				usable = append(usable, o.ID)
			}
		}
		if len(usable) == 1 {
			f.Values.Set(pick.key, itoa64(usable[0]))
		}
	}
	if raw := f.Values.Get("plan"); raw != "" {
		if p, err := parsePlan(raw); err == nil {
			v.Plan = &p
		}
	}
	// Claude's recommendation is the default choice once there is one.
	if f.Get("containers") == "" || (f.Get("containers") == containersClaude && (v.Plan == nil || v.Plan.Containers == nil)) {
		if v.Plan != nil && v.Plan.Containers != nil {
			f.Values.Set("containers", containersClaude)
		} else {
			f.Values.Set("containers", containersApp)
		}
	}
	scratch := formData{Values: f.Values, Errors: formErrors{}}
	wf := parseWizardFields(scratch)
	if t, err := wizardTemplate(wf, v.Plan); err == nil && scratch.Errors["dev_port"] == "" && scratch.Errors["prod_port"] == "" && scratch.Errors["app_port"] == "" {
		v.Services, v.Postgres = describeTemplate(t), t.Postgres
	} else if err != nil {
		v.TemplateErr = err.Error()
	}
	// Hostnames through the nodes' tunnels (issue #142).
	if c, err := s.cfClient(ctx); err == nil && c != nil {
		v.Cloudflare = true
		cctx, cancel := context.WithTimeout(ctx, cloudflareTimeout)
		zs, err := s.zones(cctx, c)
		cancel()
		if err != nil {
			v.ZoneErr = "The domains could not be listed: " + err.Error()
		}
		for _, z := range zs {
			v.Zones = append(v.Zones, z.Name)
		}
		v.DevTunnel, v.ProdTunnel = s.tunnelState(ctx, wf.DevNode), s.tunnelState(ctx, wf.ProdNode)
	}
	return v, nil
}

func (s *Server) renderWizard(w http.ResponseWriter, r *http.Request, status int, f formData, planErr string) {
	v, err := s.wizardView(r.Context(), f)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	v.PlanError = planErr
	v.Fragment = wantsFragment(r)
	if wantsFragment(r) {
		s.fragment(w, r, status, "project_wizard", "wizard-form", v)
		return
	}
	s.page(w, r, status, "project_wizard", "projects", "New project", v)
}

func (s *Server) handleProjectWizard(w http.ResponseWriter, r *http.Request) {
	// No default public ports (issue #164): the administrator picks them.
	f := formData{Values: map[string][]string{"app_port": {"8080"}}, Errors: formErrors{}}
	v, err := s.wizardView(r.Context(), f)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	v.Restore = true
	s.page(w, r, http.StatusOK, "project_wizard", "projects", "New project", v)
}

// handleWizardForm re-renders the form after a change of the containers
// or a node (the containers' description, the app port field and the
// hostname fields depend on them). It saves and validates nothing; the
// plan is kept, since it does not depend on them.
func (s *Server) handleWizardForm(w http.ResponseWriter, r *http.Request) {
	f := newForm(r)
	if f.Values.Get("app_port") == "" {
		f.Values.Set("app_port", "8080")
	}
	f.Values.Del("confirm")
	// Random port and the ports' availability on their nodes (issue #164).
	if k := f.Values.Get("random_port"); wizardPortFields[k] != "" {
		s.randomWizardPort(r.Context(), f, k)
	}
	f.Values.Del("random_port")
	s.wizardPortChecks(r.Context(), f)
	s.renderWizard(w, r, http.StatusOK, f, "")
}

// planPrompt is the planner's user turn.
func planPrompt(w wizardFields, plan *projectPlan, answers string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Project name: %s\nPublic port on the dev node: %d\nPublic port on the prod node: %d\nRecommended managed PostgreSQL version: %d\n",
		w.Name, w.DevPort, w.ProdPort, deploy.DefaultPostgres)
	fmt.Fprintf(&b, "\nDescription:\n%s\n", w.Description)
	if plan != nil && answers != "" {
		fmt.Fprintf(&b, "\nYour previous plan's summary: %s\n\n%s\n", plan.Summary, answers)
	}
	return b.String()
}

// planRequest builds the planner's request: base prompt, instructions;
// there is no project yet, so no project context, only the instance's tech
// preferences (issue #184).
func (s *Server) planRequest(ctx context.Context, userTurn string) llm.Request {
	return llm.Request{
		Model:        llm.Lookup(s.catalog(ctx), planModel),
		System:       prompt.WithProjectContext(prompt.SystemFor("core", planInstructions, false), prompt.Project{TechPrefs: s.store.TechPrefsNote(ctx, 0)}, ""),
		SystemPrefix: prompt.CachePrefix("core", false),
		Prompt:       userTurn,
		Effort:       planEffort,
		MaxTokens:    planMaxTokens,
		OutputSchema: planSchema,
	}
}

// handleWizardPlan asks the planner for requirements and questions and
// re-renders the form with them (the dynamic fields).
func (s *Server) handleWizardPlan(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	f := newForm(r)
	wf := parseWizardFields(f)
	delete(f.Errors, "containers") // chosen after planning
	delete(f.Errors, "app_port")
	var prev *projectPlan
	answers := ""
	if raw := f.Values.Get("plan"); raw != "" {
		if p, err := parsePlan(raw); err == nil {
			prev = &p
			if got := wizardAnswers(p, f); len(got) > 0 {
				answers = ticketAnswersText(p.Questions, got)
			}
			for k := range f.Errors { // answers are optional while planning
				if strings.HasPrefix(k, "q") {
					delete(f.Errors, k)
				}
			}
		}
	}
	if f.Errors.any() {
		s.renderWizard(w, r, http.StatusUnprocessableEntity, f, "")
		return
	}
	if key, _ := s.APIKey(ctx); key == "" {
		s.renderWizard(w, r, http.StatusUnprocessableEntity, f, "No Anthropic API key is set: add one on the Settings page, or use the basic form.")
		return
	}
	cctx, cancel := context.WithTimeout(ctx, planTimeout)
	defer cancel()
	req := s.planRequest(cctx, planPrompt(wf, prev, answers))
	res, err := s.llm.Generate(cctx, req, nil)
	if res.ServedModel == "" {
		res.ServedModel = req.Model.ID
	}
	if res.InputTokens+res.CacheReadTokens+res.CacheWriteTokens+res.OutputTokens > 0 {
		_ = s.store.RecordProjectPlan(context.WithoutCancel(ctx), wf.Name, store.ModelUsage{Model: res.ServedModel,
			Input: res.InputTokens, CacheRead: res.CacheReadTokens, CacheWrite: res.CacheWriteTokens, Output: res.OutputTokens})
	}
	var plan projectPlan
	switch {
	case err != nil:
		err = errors.New(llm.Describe(err))
	// Stop reasons before output: a refusal or a cut-off reply is unusable.
	case res.StopReason != "end_turn" && res.StopReason != "stop_sequence":
		err = fmt.Errorf("the model stopped with %q", res.StopReason)
	default:
		plan, err = parsePlan(res.Text)
	}
	if err != nil {
		s.log.Warn("project planner", "err", err)
		s.renderWizard(w, r, http.StatusUnprocessableEntity, f, "Planning failed: "+err.Error()+". Try again.")
		return
	}
	// Keep answers to questions that are asked again with the same label.
	old := map[string][2]string{} // label -> (answer, other text)
	if prev != nil {
		for _, pq := range prev.Questions {
			if v := f.Values.Get(pq.ID); v != "" {
				old[pq.Label] = [2]string{v, f.Values.Get(pq.ID + "_other")}
			}
		}
	}
	for i := 1; i <= planMaxQuestions; i++ {
		f.Values.Del("q" + strconv.Itoa(i))
		f.Values.Del("q" + strconv.Itoa(i) + "_other")
	}
	for _, q := range plan.Questions {
		if a, ok := old[q.Label]; ok && (q.Type != store.QuestionChoice || a[0] == planOther || slices.Contains(q.Options, a[0])) {
			f.Values.Set(q.ID, a[0])
			f.Values.Set(q.ID+"_other", a[1])
		}
	}
	// The first recommendation becomes the choice; later plans keep the
	// administrator's.
	if plan.Containers != nil && (prev == nil || prev.Containers == nil) {
		f.Values.Set("containers", containersClaude)
	}
	f.Values.Set("plan", plan.raw())
	s.renderWizard(w, r, http.StatusOK, f, "")
}

// wizardAnswers validates the answers to the plan's questions (adding
// errors to f) and resolves "Other" choices to their text.
func wizardAnswers(p projectPlan, f formData) map[string]string {
	fields := make([]store.QuestionField, len(p.Questions))
	copy(fields, p.Questions)
	vals := formData{Values: map[string][]string{}, Errors: f.Errors}
	for i, q := range fields {
		v := f.Values.Get(q.ID)
		if q.Type == store.QuestionChoice && v == planOther {
			// The free answer replaces the choice: check it as a text field.
			fields[i].Type = store.QuestionText
			v = f.Values.Get(q.ID + "_other")
		}
		vals.Values.Set(q.ID, v)
	}
	return parseAnswers(fields, vals)
}

// wizardSpec is the confirmed specification: the build's input and the
// project's first context (the context refresh after the first merge
// replaces it with one derived from the code).
func wizardSpec(w wizardFields, p projectPlan, answers map[string]string, t compose.Template) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# %s\n\n%s\n\n%s\n\n## Deployment\n\n- Public port on the dev node: %d\n- Public port on the prod node: %d\n",
		w.Name, w.Description, p.Summary, w.DevPort, w.ProdPort)
	if _, port, ok := t.Primary(); ok {
		fmt.Fprintf(&b, "- The app's main port inside its container: %d\n", port.Container)
	}
	b.WriteString(templateSpecText(t))
	for _, h := range w.Hosts {
		if h.Sub != "" {
			fmt.Fprintf(&b, "- Public hostname (%s, through a Cloudflare tunnel, HTTPS at Cloudflare): %s\n", h.Env, h.Hostname())
		}
	}
	if len(p.Requirements) > 0 {
		b.WriteString("\n## Requirements\n\n")
		for _, r := range p.Requirements {
			fmt.Fprintf(&b, "- %s\n", r)
		}
	}
	if len(p.Questions) > 0 {
		b.WriteString("\n## Decisions\n")
		for _, q := range p.Questions {
			a := answers[q.ID]
			if a == "" {
				a = "(no answer: choose a sensible default)"
			}
			fmt.Fprintf(&b, "\n- %s\n  %s\n", q.Label, a)
		}
	}
	return strings.TrimSpace(b.String())
}

// handleWizardBuild creates the project from the confirmed form and starts
// its Initial build.
func (s *Server) handleWizardBuild(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	f := newForm(r)
	wf := parseWizardFields(f)
	plan, err := parsePlan(f.Values.Get("plan"))
	if err != nil {
		s.renderWizard(w, r, http.StatusUnprocessableEntity, f, "Plan the project with Claude first.")
		return
	}
	answers := wizardAnswers(plan, f)
	tmpl, terr := wizardTemplate(wf, &plan)
	if terr != nil && f.Errors["containers"] == "" && !f.Errors.any() {
		f.Errors["containers"] = terr.Error()
	}
	if f.Values.Get("confirm") != "yes" {
		f.Errors["confirm"] = "Confirm that the form is filled out correctly."
	}
	if key, _ := s.APIKey(ctx); key == "" {
		s.renderWizard(w, r, http.StatusUnprocessableEntity, f, "No Anthropic API key is set: add one on the Settings page.")
		return
	}
	cfg := store.DeployConfig{Target: store.TargetNode, Kind: store.DeployCompose, ProdBranch: store.DefaultProdBranch, BlockOn: store.BlockMedium,
		ProdNodeID: wf.ProdNode, DevNodeID: wf.DevNode, Enabled: wf.ProdNode != 0 || wf.DevNode != 0,
		SkipReview: f.checked("skip_review")} // the administrator's choice (issue #153)
	if !f.Errors.any() {
		cfg = store.TemplateConfig(cfg, tmpl)
		var ae *store.NodeAssignError
		if err := s.store.CheckDeployNodes(ctx, wf.Name, cfg); errors.As(err, &ae) {
			field := ae.Field
			switch field {
			case "static_port":
				field = "prod_port"
			case "dev_port", "prod_port":
			case "deploy_dir":
				field = "name"
			default:
				field = "containers"
			}
			f.Errors[field] = ae.Msg
		} else if err != nil {
			s.serverError(w, r, err)
			return
		}
	}
	var zones map[string]cloudflare.Zone
	if !f.Errors.any() {
		zones = s.checkWizardHosts(ctx, f, wf.Hosts)
	}
	if f.Errors.any() {
		s.renderWizard(w, r, http.StatusUnprocessableEntity, f, "")
		return
	}
	spec := wizardSpec(wf, plan, answers, tmpl)
	pctx := spec
	if len([]rune(pctx)) > analyze.MaxContext {
		pctx = string([]rune(pctx)[:analyze.MaxContext])
	}
	id, err := s.store.CreateProject(ctx, store.Project{Name: wf.Name, Description: wf.Description, DefaultBranch: "main", Context: pctx,
		AgentDownloads: f.checked("agent_downloads"), NoMadeIn: f.checked("made_in_off")})
	if errors.Is(err, store.ErrConflict) {
		f.Errors["name"] = "A project with this name already exists."
		s.renderWizard(w, r, http.StatusUnprocessableEntity, f, "")
		return
	}
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	s.seedProjectWorkflows(ctx, id)
	_ = s.store.AddProjectEvent(ctx, id, "info", "project.saved", "Project \""+wf.Name+"\" created with the new-project wizard")
	setup := "/projects/" + itoa64(id) + "/setup"
	fail := func(what string, err error) {
		s.log.Error("project wizard", "project", id, "step", what, "err", err)
		_ = s.store.AddProjectEvent(ctx, id, "error", "project.build_failed", fmt.Sprintf("The new-project wizard could not %s: %v", what, err))
		s.setFlash(w, r, "error", fmt.Sprintf("The project was created, but Copperforge could not %s: %v", what, err))
		s.redirect(w, r, setup)
	}
	cfg.ProjectID = id
	// Saved before the run is created, so the build gets the deployment note.
	if err := s.store.SaveDeployConfig(ctx, cfg); err != nil {
		fail("save its deployment settings", err)
		return
	}
	// The chosen containers become its container template (issues #143,
	// #147). The compose files are committed with the first template
	// change on the Docker tab; deployments compile the stored template.
	if _, err := s.store.SaveContainerTemplate(ctx, id, tmpl); err != nil {
		fail("save its container template", err)
		return
	}
	if cfg.SkipReview {
		_ = s.store.AddProjectEvent(ctx, id, "warn", "deploy.settings", "The new-project wizard set the project to deploy without a security review")
	}
	_ = s.store.AddProjectEvent(ctx, id, "info", "docker.template", "Container template from the new-project wizard ("+wizardChoiceName(wf.Containers)+")")
	routeProblems := s.addWizardRoutes(ctx, id, wf.Hosts, zones)
	bwf, _, _, err := s.ensureInternal(ctx, id, store.GlobalBuild, true)
	if err != nil {
		fail("create its Initial build workflow", err)
		return
	}
	input := "Build the first version of this project from its specification:\n\n" + spec
	if _, err := s.startRun(r, bwf, "manual", input, nil); err != nil {
		fail("start the build", err)
		return
	}
	if len(routeProblems) > 0 {
		s.setFlash(w, r, "error", "Project created and the first build has started, but a hostname could not be set up ("+strings.Join(routeProblems, "; ")+"). Add it on the node's Tunnels tab.")
	} else {
		s.setFlash(w, r, "ok", "Project created; the first build has started.")
	}
	s.redirect(w, r, setup)
}

// wizardChoiceName names a container choice for the activity log.
func wizardChoiceName(c string) string {
	if c == containersClaude {
		return "Claude's recommendation"
	}
	if p, ok := compose.PresetByKey(c); ok {
		return p.Name
	}
	return c
}
