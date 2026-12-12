package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"copperforge/internal/compose"
	"copperforge/internal/deploy"
	"copperforge/internal/gitrepo"
	"copperforge/internal/store"
)

// The Docker tab (issue #143): the project's container template, as
// structured fields (services with their ports, mounts and environment;
// volumes, networks and the managed database), compiled into docker
// compose files that Copperforge commits to the project's default branch
// on every change (Server.saveTemplate). Runs may propose a template
// (propose_container_template); a proposal changes nothing until an
// administrator accepts it here.

// Extra empty rows a service form offers for new ports, mounts and
// variables (no JavaScript: each save adds more).
const (
	newPortRows  = 2
	newMountRows = 2
	newEnvRows   = 3
	newVolRows   = 2
	newNetRows   = 2
	// proposalsShown bounds the proposals listed.
	proposalsShown = 20
)

// dockerTab is the Docker tab's data.
type dockerTab struct {
	Has      bool // the project has a template
	Spec     compose.Template
	Dir      string // the app directory on the nodes
	Files    compose.Files
	Compiled string // the commit that last wrote the files ("" = never)
	Error    string // the last compile/commit failure
	Drift    bool   // the default branch's files differ from the template's
	Missing  bool   // the default branch has no compiled files
	Edit     string // the service whose form is open
	Form     formData
	FormFor  string // which form Form belongs to: "service", "storage" or "add"
	Problems []string
	Config   store.DeployConfig
	Global   bool // deployments on for the instance

	Proposals []proposalView
}

// proposalView is a proposal with its diff against the current template.
type proposalView struct {
	store.TemplateProposal
	Diff     diffView
	Offered  bool   // its PostgreSQL version is offered
	Problems string // why it cannot be accepted now ("" = it can)
}

// diffView is what the diff-body partial shows.
type diffView struct {
	Lines     []gitrepo.DiffLine
	Note      string
	Truncated bool
}

// Presets are the built-in presets.
func (t dockerTab) Presets() []compose.Preset { return compose.Presets }

// PostgresVersions are the managed database's versions.
func (t dockerTab) PostgresVersions() []int { return deploy.PostgresVersions }

// DefaultPostgres is the version preselected for a new database.
func (t dockerTab) DefaultPostgres() int { return deploy.DefaultPostgres }

// Container is a service's container name on the nodes.
func (t dockerTab) Container(name string) string { return compose.Resource(t.Dir, name) }

// VolumeName is a volume's name on the nodes.
func (t dockerTab) VolumeName(v compose.Volume) string {
	if v.Legacy {
		return compose.LegacyVolume(t.Dir)
	}
	return compose.Resource(t.Dir, v.Name)
}

// DBName is the managed database's container name on the nodes.
func (t dockerTab) DBName() string { return deploy.DBResource(t.Dir) }

// FilePaths are the compiled files' paths.
func (t dockerTab) FilePaths() []string {
	return []string{compose.BaseFile, compose.DevFile, compose.ProdFile}
}

// Published lists an environment's public ports.
func (t dockerTab) Published(env string) []compose.Published { return t.Spec.Published(env) }

// PendingCount is the number of pending proposals.
func (t dockerTab) PendingCount() int {
	n := 0
	for _, p := range t.Proposals {
		if p.Status == store.ProposalPending {
			n++
		}
	}
	return n
}

// Rows are a list's form row indexes: the existing entries plus extra
// empty ones.
func rows(n, extra int) []int {
	out := make([]int, n+extra)
	for i := range out {
		out[i] = i
	}
	return out
}

// ServiceForm is the open service's form rows.
func (t dockerTab) ServiceForm() serviceFormView {
	n, _ := strconv.Atoi(t.Form.Get("rows_p"))
	m, _ := strconv.Atoi(t.Form.Get("rows_m"))
	e, _ := strconv.Atoi(t.Form.Get("rows_e"))
	return serviceFormView{Ports: rows(n, 0), Mounts: rows(m, 0), Env: rows(e, 0)}
}

// StorageForm is the storage form's rows.
func (t dockerTab) StorageForm() serviceFormView {
	v, _ := strconv.Atoi(t.Form.Get("rows_v"))
	n, _ := strconv.Atoi(t.Form.Get("rows_n"))
	return serviceFormView{Volumes: rows(v, 0), Networks: rows(n, 0)}
}

// serviceFormView holds a form's row indexes.
type serviceFormView struct{ Ports, Mounts, Env, Volumes, Networks []int }

// Others are the services other than the open one.
func (t dockerTab) Others() []string {
	var out []string
	for _, s := range t.Spec.Services {
		if s.Name != t.Edit {
			out = append(out, s.Name)
		}
	}
	return out
}

// Field returns a form value by composed name ("p" 2 "container" -> p2_container).
func (t dockerTab) Field(prefix string, i int, name string) string {
	return t.Form.Get(fmt.Sprintf("%s%d_%s", prefix, i, name))
}

// FieldName composes a row field's name.
func (t dockerTab) FieldName(prefix string, i int, name string) string {
	return fmt.Sprintf("%s%d_%s", prefix, i, name)
}

// HasValue reports whether a multi-valued field holds v.
func (t dockerTab) HasValue(name, v string) bool {
	for _, x := range t.Form.Values[name] {
		if x == v {
			return true
		}
	}
	return false
}

func dockerURL(id int64) string { return "/projects/" + itoa64(id) + "/docker" }

// loadDockerTab fills the Docker tab. form, when not nil, is a posted
// form to show again with its errors (FormFor says which).
func (s *Server) loadDockerTab(ctx context.Context, p store.Project, edit string, form *formData, formFor string) (dockerTab, error) {
	t := dockerTab{Edit: edit}
	var err error
	if t.Config, err = s.store.GetDeployConfig(ctx, p.ID); err != nil {
		return t, err
	}
	t.Global, _ = s.store.DeploymentsEnabled(ctx)
	t.Dir = store.AppDirName(t.Config.DeployDir, p.Name)
	tmpl, err := s.store.GetContainerTemplate(ctx, p.ID)
	switch {
	case err == nil:
		t.Has, t.Spec, t.Compiled, t.Error = true, tmpl.Spec, tmpl.CompiledCommit, tmpl.CompileError
		if t.Files, err = compose.Compile(t.Spec, t.Dir); err != nil {
			t.Error = err.Error()
		} else {
			t.Drift, t.Missing = s.templateDrift(p, t.Files)
		}
	case errors.Is(err, store.ErrNotFound):
	default:
		return t, err
	}
	if _, ok := t.Spec.Service(edit); !ok && formFor != "service" {
		t.Edit = ""
	}
	switch {
	case form != nil:
		t.Form, t.FormFor = *form, formFor
	case t.Edit != "":
		sv, _ := t.Spec.Service(t.Edit)
		t.Form, t.FormFor = serviceForm(sv), "service"
	default:
		t.Form, t.FormFor = storageForm(t.Spec), "storage"
	}
	list, err := s.store.ListTemplateProposals(ctx, p.ID, proposalsShown)
	if err != nil {
		return t, err
	}
	for _, pr := range list {
		t.Proposals = append(t.Proposals, s.proposalView(t, pr))
	}
	return t, nil
}

// templateDrift compares the compiled files with the default branch's
// (missing: none there yet).
func (s *Server) templateDrift(p store.Project, files compose.Files) (drift, missing bool) {
	for path, want := range files.Map() {
		got, err := s.repos.Manager().ReadFile(p.ID, p.DefaultBranch, path)
		switch {
		case errors.Is(err, gitrepo.ErrFileNotFound):
			missing = true
		case err != nil:
			return false, false // unreadable (no repository yet): say nothing
		case string(got) != want:
			drift = true
		}
	}
	return drift && !missing, missing
}

// proposalView diffs a proposal's compiled files against the template's.
func (s *Server) proposalView(t dockerTab, pr store.TemplateProposal) proposalView {
	v := proposalView{TemplateProposal: pr, Offered: true}
	if pr.SpecError != "" {
		v.Problems = pr.SpecError
		return v
	}
	if pr.Spec.Postgres != 0 && !deploy.ValidPostgresMajor(pr.Spec.Postgres) {
		v.Offered = false
		v.Problems = fmt.Sprintf("PostgreSQL %d is not offered.", pr.Spec.Postgres)
	}
	if pr.Status != store.ProposalPending {
		return v
	}
	files, err := compose.Compile(pr.Spec, t.Dir)
	if err != nil {
		v.Problems = err.Error()
		return v
	}
	var lines []gitrepo.DiffLine
	for _, path := range t.FilePaths() {
		old := t.Files.Map()[path]
		if !t.Has {
			old = ""
		}
		d := compose.LineDiff(old, files.Map()[path])
		if !compose.Changed(d) {
			continue
		}
		lines = append(lines, gitrepo.DiffLine{Kind: "hunk", Text: "@@ " + path + " @@"})
		for _, l := range d {
			kind := map[byte]string{' ': "ctx", '-': "del", '+': "add"}[l.Op]
			lines = append(lines, gitrepo.DiffLine{Kind: kind, Text: string(l.Op) + l.Text})
			if len(lines) >= gitrepo.MaxDiffLines {
				v.Diff.Truncated = true
				break
			}
		}
		if v.Diff.Truncated {
			break
		}
	}
	v.Diff.Lines = lines
	if len(lines) == 0 {
		v.Diff.Note = "The proposal compiles to the same files as the current template."
	}
	return v
}

func (s *Server) handleProjectDocker(w http.ResponseWriter, r *http.Request) {
	d, ok := s.loadProjectTab(w, r, "docker")
	if !ok {
		return
	}
	var err error
	if d.Docker, err = s.loadDockerTab(r.Context(), d.Project, r.URL.Query().Get("edit"), nil, ""); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.renderProjectTab(w, r, d)
}

// renderDockerForm re-renders the Docker tab with a posted form's errors.
func (s *Server) renderDockerForm(w http.ResponseWriter, r *http.Request, d projectDetail, edit string, f formData, formFor string) {
	var err error
	if d.Docker, err = s.loadDockerTab(r.Context(), d.Project, edit, &f, formFor); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.renderProjectTabStatus(w, r, d, http.StatusUnprocessableEntity)
}

// saveTemplate stores a template, compiles it and commits the compose
// files to the project's default branch (then everything a change of that
// branch starts: afterMerge). It returns the cleaned template and a note
// for the flash; template and node-check errors come back unsaved.
func (s *Server) saveTemplate(ctx context.Context, p store.Project, t compose.Template, what string) (compose.Template, string, error) {
	if t.Postgres != 0 && !deploy.ValidPostgresMajor(t.Postgres) {
		return t, "", &compose.Error{Problems: []compose.Problem{{Field: "postgres", Msg: fmt.Sprintf("PostgreSQL %d is not offered: choose a version from the list.", t.Postgres)}}}
	}
	t, err := s.store.SaveContainerTemplate(ctx, p.ID, t)
	if err != nil {
		return t, "", err
	}
	_ = s.store.AddProjectEvent(ctx, p.ID, "info", "docker.template", "Container template saved: "+what)
	go s.tunnelsAfterDeploySave(p.ID) // tunnel routes follow the primary port (issue #142)
	return t, s.commitTemplate(ctx, p, t, what), nil
}

// commitTemplate compiles a saved template and commits its files; it
// returns a note and records the outcome on the template.
func (s *Server) commitTemplate(ctx context.Context, p store.Project, t compose.Template, what string) string {
	bg := context.WithoutCancel(ctx)
	cfg, _ := s.store.GetDeployConfig(ctx, p.ID)
	files, err := compose.Compile(t, store.AppDirName(cfg.DeployDir, p.Name))
	if err != nil {
		_ = s.store.SetTemplateCompiled(bg, p.ID, "", err.Error())
		return "The template could not be compiled: " + err.Error()
	}
	var changes []gitrepo.Change
	for _, path := range []string{compose.BaseFile, compose.DevFile, compose.ProdFile} {
		changes = append(changes, gitrepo.Change{Path: path, Content: []byte(files.Map()[path])})
	}
	msg := "chore(docker): compile the container template\n\n" + strings.Join(strings.Fields(what), " ") + "\n\nGenerated by Copperforge from the project's Docker tab."
	res, err := s.repos.CommitDefault(ctx, p.ID, changes, msg, "the compose files of the container template")
	if err != nil {
		_ = s.store.SetTemplateCompiled(bg, p.ID, "", "commit: "+err.Error())
		return "The compose files could not be committed: " + err.Error() + " Deployments run the files compiled from the template either way."
	}
	_ = s.store.SetTemplateCompiled(bg, p.ID, res.Commit, "")
	if !res.Changed {
		return "The compose files on " + p.DefaultBranch + " are up to date."
	}
	note := "Committed the compose files to " + p.DefaultBranch + " (" + shortHash(res.Commit) + ")."
	if after := s.afterMerge(ctx, p.ID, "the container template", ""); after != "" {
		note += " " + after
	}
	return note
}

func shortHash(h string) string {
	if len(h) > 10 {
		return h[:10]
	}
	return h
}

// templateProblems puts a save error's problems into the form; it returns
// false for other errors.
func templateProblems(err error, f formData) bool {
	var ae *store.NodeAssignError
	switch {
	case errors.As(err, &ae):
		f.Errors["template"] = ae.Msg
		return true
	case errors.Is(err, compose.ErrInvalid):
		var msgs []string
		for _, p := range compose.Problems(err) {
			msgs = append(msgs, p.Msg)
		}
		f.Errors["template"] = strings.Join(msgs, " ")
		return true
	}
	return false
}

// handleDockerAdd adds a preset (or an empty custom service), creating
// the template when the project has none.
func (s *Server) handleDockerAdd(w http.ResponseWriter, r *http.Request) {
	d, ok := s.loadProjectTab(w, r, "docker")
	if !ok {
		return
	}
	ctx := r.Context()
	p := d.Project
	f := newForm(r)
	cur, err := s.store.GetContainerTemplate(ctx, p.ID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		s.serverError(w, r, err)
		return
	}
	spec := cur.Spec
	key := f.Get("preset")
	name := f.text("name", "Service name", false, 30)
	var added string
	switch key {
	case "custom":
		if name == "" {
			f.Errors["name"] = "Name the new service."
			break
		}
		if !compose.ValidName(name) {
			f.Errors["name"] = "Use a lowercase letter, then lowercase letters and digits (at most 30)."
			break
		}
		if _, taken := spec.Service(name); taken {
			f.Errors["name"] = "A service with this name exists."
			break
		}
		spec.Services = append(spec.Services, compose.Service{Name: name, Source: compose.SourceBuild, Context: ".", Dockerfile: "Dockerfile", EnvFile: true})
		added = name
	case compose.PresetPostgres:
		major, _ := strconv.Atoi(f.Get("postgres"))
		if !deploy.ValidPostgresMajor(major) {
			major = deploy.DefaultPostgres
		}
		if len(spec.Services) == 0 {
			f.Errors["preset"] = "Add the app's service first: the database runs next to it."
			break
		}
		if spec, err = compose.AddPreset(spec, key, compose.PresetOptions{Postgres: major}); err != nil {
			f.Errors["preset"] = err.Error() + "."
		}
	default:
		if _, ok := compose.PresetByKey(key); !ok {
			f.Errors["preset"] = "Choose a preset."
			break
		}
		if name != "" && !compose.ValidName(name) {
			f.Errors["name"] = "Use a lowercase letter, then lowercase letters and digits (at most 30)."
			break
		}
		opts := compose.PresetOptions{Name: name}
		if len(spec.Services) == 0 {
			// The first public service keeps the ports the project had.
			cfg, _ := s.store.GetDeployConfig(ctx, p.ID)
			if cfg.StaticPort > 0 {
				opts.ProdPort, opts.DevPort = cfg.StaticPort, cfg.DevPort
			}
		}
		n := len(spec.Services)
		if spec, err = compose.AddPreset(spec, key, opts); err != nil {
			f.Errors["preset"] = err.Error() + "."
			break
		}
		if len(spec.Services) > n {
			added = spec.Services[n].Name
		}
	}
	if f.Errors.any() {
		s.renderDockerForm(w, r, d, "", f, "add")
		return
	}
	pr, _ := compose.PresetByKey(key)
	what := "added " + map[bool]string{true: "the service " + added, false: pr.Name}[added != ""]
	_, note, err := s.saveTemplate(ctx, p, spec, what)
	if err != nil {
		if templateProblems(err, f) {
			s.renderDockerForm(w, r, d, "", f, "add")
			return
		}
		s.storeError(w, r, err)
		return
	}
	s.setFlash(w, r, "ok", "Container template saved ("+what+"). "+note)
	target := dockerURL(p.ID)
	if added != "" {
		target += "?edit=" + added + "#docker-service-" + added
	}
	s.redirect(w, r, target)
}

// serviceForm fills a service's form, with empty rows for new entries.
func serviceForm(sv compose.Service) formData {
	v := map[string][]string{
		"name": {sv.Name}, "source": {sv.Source}, "image": {sv.Image}, "context": {sv.Context}, "dockerfile": {sv.Dockerfile},
		"command": {strings.Join(sv.Command, "\n")}, "restart": {sv.Restart}, "networks": sv.Networks, "depends_on": sv.DependsOn,
		"preset": {sv.Preset},
	}
	if sv.MemoryMB > 0 {
		v["memory_mb"] = []string{strconv.Itoa(sv.MemoryMB)}
	}
	if sv.EnvFile {
		v["env_file"] = []string{"on"}
	}
	if sv.Database {
		v["database"] = []string{"on"}
	}
	set := func(prefix string, i int, name, val string) {
		if val != "" {
			v[fmt.Sprintf("%s%d_%s", prefix, i, name)] = []string{val}
		}
	}
	primary := ""
	for i, p := range sv.Ports {
		set("p", i, "container", strconv.Itoa(p.Container))
		set("p", i, "proto", p.Proto())
		if p.Public {
			set("p", i, "public", "on")
			set("p", i, "prod", strconv.Itoa(p.Prod))
			if p.Dev > 0 {
				set("p", i, "dev", strconv.Itoa(p.Dev))
			}
		}
		if p.Primary {
			primary = strconv.Itoa(i)
		}
	}
	v["primary"] = []string{primary}
	for i, m := range sv.Mounts {
		set("m", i, "kind", m.Kind)
		set("m", i, "source", m.Source)
		set("m", i, "target", m.Target)
		if m.ReadOnly {
			set("m", i, "ro", "on")
		}
	}
	for i, e := range sv.Env {
		set("e", i, "scope", e.Scope)
		set("e", i, "key", e.Key)
		v[fmt.Sprintf("e%d_value", i)] = []string{e.Value}
	}
	v["rows_p"] = []string{strconv.Itoa(len(sv.Ports) + newPortRows)}
	v["rows_m"] = []string{strconv.Itoa(len(sv.Mounts) + newMountRows)}
	v["rows_e"] = []string{strconv.Itoa(len(sv.Env) + newEnvRows)}
	return formData{Values: v, Errors: formErrors{}}
}

// rowCount reads a form's row count, bounded.
func rowCount(f formData, name string, max int) int {
	n, err := strconv.Atoi(f.Get(name))
	if err != nil || n < 0 {
		return 0
	}
	return min(n, max)
}

// serviceFromForm reads a service form over the saved service.
func serviceFromForm(f formData, prev compose.Service) compose.Service {
	sv := prev
	sv.Name = f.text("name", "Service name", true, 30)
	if sv.Name != "" && !compose.ValidName(sv.Name) {
		f.Errors["name"] = "Use a lowercase letter, then lowercase letters and digits (at most 30)."
	}
	sv.Source = f.Get("source")
	if sv.Source != compose.SourceBuild && sv.Source != compose.SourceImage {
		f.Errors["source"] = "Build it from the repository or use an image."
	}
	sv.Image = f.text("image", "Image", sv.Source == compose.SourceImage, 255)
	sv.Context = f.text("context", "Build context", false, 255)
	sv.Dockerfile = f.text("dockerfile", "Dockerfile", false, 255)
	sv.Command = nil
	for _, line := range strings.Split(strings.ReplaceAll(f.Get("command"), "\r\n", "\n"), "\n") {
		if strings.TrimSpace(line) != "" {
			sv.Command = append(sv.Command, line)
		}
	}
	sv.Restart = f.Get("restart")
	sv.EnvFile = f.checked("env_file")
	sv.Database = f.checked("database")
	sv.Networks = f.Values["networks"]
	sv.DependsOn = f.Values["depends_on"]
	sv.MemoryMB = 0
	if strings.TrimSpace(f.Get("memory_mb")) != "" {
		sv.MemoryMB = int(f.number("memory_mb", "Memory limit", compose.MinMemoryMB, compose.MaxMemoryMB))
	}
	sv.Ports = nil
	primary := f.Get("primary")
	for i := range rowCount(f, "rows_p", compose.MaxPorts+newPortRows) {
		key := func(n string) string { return fmt.Sprintf("p%d_%s", i, n) }
		if strings.TrimSpace(f.Get(key("container"))) == "" {
			continue
		}
		p := compose.Port{Container: int(f.number(key("container"), "Container port", 1, 65535)), Protocol: f.Get(key("proto")),
			Public: f.checked(key("public")), Primary: primary == strconv.Itoa(i)}
		if p.Public {
			p.Prod = int(f.number(key("prod"), "Public port", 1, 65535))
			if strings.TrimSpace(f.Get(key("dev"))) != "" {
				p.Dev = int(f.number(key("dev"), "Dev public port", 1, 65535))
			}
		}
		sv.Ports = append(sv.Ports, p)
	}
	sv.Mounts = nil
	for i := range rowCount(f, "rows_m", compose.MaxMounts+newMountRows) {
		key := func(n string) string { return fmt.Sprintf("m%d_%s", i, n) }
		if strings.TrimSpace(f.Get(key("target"))) == "" {
			continue
		}
		sv.Mounts = append(sv.Mounts, compose.Mount{Kind: f.Get(key("kind")), Source: strings.TrimSpace(f.Get(key("source"))),
			Target: strings.TrimSpace(f.Get(key("target"))), ReadOnly: f.checked(key("ro"))})
	}
	sv.Env = nil
	for i := range rowCount(f, "rows_e", compose.MaxEnv+newEnvRows) {
		key := func(n string) string { return fmt.Sprintf("e%d_%s", i, n) }
		if strings.TrimSpace(f.Get(key("key"))) == "" {
			continue
		}
		sv.Env = append(sv.Env, compose.EnvVar{Scope: f.Get(key("scope")), Key: strings.TrimSpace(f.Get(key("key"))), Value: f.Get(key("value"))})
	}
	return sv
}

// handleDockerService saves one service's form.
func (s *Server) handleDockerService(w http.ResponseWriter, r *http.Request) {
	d, ok := s.loadProjectTab(w, r, "docker")
	if !ok {
		return
	}
	ctx := r.Context()
	p := d.Project
	name := r.PathValue("name")
	cur, err := s.store.GetContainerTemplate(ctx, p.ID)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	prev, found := cur.Spec.Service(name)
	if !found {
		s.notFound(w, r)
		return
	}
	f := newForm(r)
	if k := f.Values.Get("random_port"); k != "" {
		// Random (issue #164): fill one host port with a port free on its
		// environment's node and show the form again, saving nothing.
		f.Values.Del("random_port")
		s.randomDockerPort(ctx, p.ID, f, k)
		s.renderDockerForm(w, r, d, name, f, "service")
		return
	}
	sv := serviceFromForm(f, prev)
	if _, taken := cur.Spec.Service(sv.Name); taken && sv.Name != name {
		f.Errors["name"] = "Another service has this name."
	}
	if f.Errors.any() {
		s.renderDockerForm(w, r, d, name, f, "service")
		return
	}
	spec := cur.Spec
	spec.Services = append([]compose.Service(nil), spec.Services...)
	for i := range spec.Services {
		if spec.Services[i].Name == name {
			spec.Services[i] = sv
		}
		for j, dep := range spec.Services[i].DependsOn { // a rename follows
			if dep == name && sv.Name != name {
				spec.Services[i].DependsOn[j] = sv.Name
			}
		}
	}
	_, note, err := s.saveTemplate(ctx, p, spec, "changed the service "+sv.Name)
	if err != nil {
		if templateProblems(err, f) {
			s.renderDockerForm(w, r, d, name, f, "service")
			return
		}
		s.storeError(w, r, err)
		return
	}
	s.setFlash(w, r, "ok", "Service "+sv.Name+" saved. "+note)
	s.redirect(w, r, dockerURL(p.ID)+"#docker-service-"+sv.Name)
}

// handleDockerServiceDelete removes a service (its volumes stay declared,
// and on the nodes Copperforge never deletes a volume).
func (s *Server) handleDockerServiceDelete(w http.ResponseWriter, r *http.Request) {
	d, ok := s.loadProjectTab(w, r, "docker")
	if !ok {
		return
	}
	if r.PostFormValue("confirm") != "yes" {
		s.errorPage(w, r, http.StatusBadRequest, "Removing a service needs confirmation: use the Remove button on the Docker tab.")
		return
	}
	ctx := r.Context()
	p := d.Project
	name := r.PathValue("name")
	cur, err := s.store.GetContainerTemplate(ctx, p.ID)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	spec := cur.Spec
	var kept []compose.Service
	for _, sv := range spec.Services {
		if sv.Name != name {
			kept = append(kept, sv)
		}
	}
	if len(kept) == len(spec.Services) {
		s.notFound(w, r)
		return
	}
	spec.Services = kept
	_, note, err := s.saveTemplate(ctx, p, spec, "removed the service "+name)
	if err != nil {
		f := formData{Values: map[string][]string{}, Errors: formErrors{}}
		if templateProblems(err, f) {
			s.renderDockerForm(w, r, d, "", f, "add")
			return
		}
		s.storeError(w, r, err)
		return
	}
	s.setFlash(w, r, "ok", "Service "+name+" removed. "+note)
	s.redirect(w, r, dockerURL(p.ID))
}

// storageForm fills the storage form: volumes, networks, the database.
func storageForm(t compose.Template) formData {
	v := map[string][]string{"postgres": {strconv.Itoa(t.Postgres)}}
	for i, vol := range t.Volumes {
		v[fmt.Sprintf("v%d_name", i)] = []string{vol.Name}
		if vol.Legacy {
			v[fmt.Sprintf("v%d_legacy", i)] = []string{"on"}
		}
	}
	for i, n := range t.Networks {
		v[fmt.Sprintf("n%d_name", i)] = []string{n.Name}
		if n.Internal {
			v[fmt.Sprintf("n%d_internal", i)] = []string{"on"}
		}
	}
	v["rows_v"] = []string{strconv.Itoa(len(t.Volumes) + newVolRows)}
	v["rows_n"] = []string{strconv.Itoa(len(t.Networks) + newNetRows)}
	return formData{Values: v, Errors: formErrors{}}
}

// handleDockerStorage saves volumes, networks and the managed database.
func (s *Server) handleDockerStorage(w http.ResponseWriter, r *http.Request) {
	d, ok := s.loadProjectTab(w, r, "docker")
	if !ok {
		return
	}
	ctx := r.Context()
	p := d.Project
	cur, err := s.store.GetContainerTemplate(ctx, p.ID)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	f := newForm(r)
	spec := cur.Spec
	spec.Volumes, spec.Networks = nil, nil
	for i := range rowCount(f, "rows_v", compose.MaxVolumes+newVolRows) {
		if n := strings.TrimSpace(f.Get(fmt.Sprintf("v%d_name", i))); n != "" {
			spec.Volumes = append(spec.Volumes, compose.Volume{Name: n, Legacy: f.checked(fmt.Sprintf("v%d_legacy", i)) && n == "data"})
		}
	}
	for i := range rowCount(f, "rows_n", compose.MaxNetworks+newNetRows) {
		if n := strings.TrimSpace(f.Get(fmt.Sprintf("n%d_name", i))); n != "" {
			spec.Networks = append(spec.Networks, compose.Network{Name: n, Internal: f.checked(fmt.Sprintf("n%d_internal", i))})
		}
	}
	major, err := strconv.Atoi(f.Get("postgres"))
	switch {
	case err != nil || major < 0:
		f.Errors["postgres"] = "Choose a PostgreSQL version from the list."
	case major == 0 && spec.Postgres != 0:
		// Off: services stop using it and go back to the .env.
		spec.Services = append([]compose.Service(nil), spec.Services...)
		for i := range spec.Services {
			if spec.Services[i].Database {
				spec.Services[i].Database, spec.Services[i].EnvFile = false, true
			}
		}
	case major != 0 && !deploy.ValidPostgresMajor(major):
		f.Errors["postgres"] = "Choose a PostgreSQL version from the list."
	}
	spec.Postgres = max(major, 0)
	if f.Errors.any() {
		s.renderDockerForm(w, r, d, "", f, "storage")
		return
	}
	_, note, err := s.saveTemplate(ctx, p, spec, "changed storage, networks or the database")
	if err != nil {
		if templateProblems(err, f) {
			s.renderDockerForm(w, r, d, "", f, "storage")
			return
		}
		s.storeError(w, r, err)
		return
	}
	s.setFlash(w, r, "ok", "Storage and networks saved. "+note)
	s.redirect(w, r, dockerURL(p.ID)+"#docker-storage")
}

// handleDockerCompile recompiles the template and commits the files
// (after a failed commit, or to overwrite edits made by hand).
func (s *Server) handleDockerCompile(w http.ResponseWriter, r *http.Request) {
	d, ok := s.loadProjectTab(w, r, "docker")
	if !ok {
		return
	}
	if r.PostFormValue("confirm") != "yes" {
		s.errorPage(w, r, http.StatusBadRequest, "Recompiling needs confirmation: use the Recompile button on the Docker tab.")
		return
	}
	ctx := r.Context()
	cur, err := s.store.GetContainerTemplate(ctx, d.Project.ID)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	note := s.commitTemplate(ctx, d.Project, cur.Spec, "recompiled the container template")
	_ = s.store.AddProjectEvent(ctx, d.Project.ID, "info", "docker.compile", "Container template recompiled: "+note)
	s.setFlash(w, r, "ok", note)
	s.redirect(w, r, dockerURL(d.Project.ID)+"#docker-files")
}

// handleDockerProposal accepts or rejects a proposal.
func (s *Server) handleDockerProposal(w http.ResponseWriter, r *http.Request) {
	d, ok := s.loadProjectTab(w, r, "docker")
	if !ok {
		return
	}
	ctx := r.Context()
	p := d.Project
	id, ok := pathID(r, "pid")
	if !ok {
		s.notFound(w, r)
		return
	}
	pr, err := s.store.GetTemplateProposal(ctx, p.ID, id)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	if pr.Status != store.ProposalPending {
		s.setFlash(w, r, "error", fmt.Sprintf("Proposal #%d was already %s.", id, pr.Status))
		s.redirect(w, r, dockerURL(p.ID))
		return
	}
	if r.PathValue("action") == "reject" {
		if err := s.store.DecideTemplateProposal(ctx, p.ID, id, store.ProposalRejected); err != nil {
			s.storeError(w, r, err)
			return
		}
		_ = s.store.AddProjectEvent(ctx, p.ID, "info", "docker.proposal_rejected", fmt.Sprintf("Container template proposal #%d rejected", id))
		s.setFlash(w, r, "ok", fmt.Sprintf("Proposal #%d rejected.", id))
		s.redirect(w, r, dockerURL(p.ID))
		return
	}
	if r.PostFormValue("confirm") != "yes" {
		s.errorPage(w, r, http.StatusBadRequest, "Accepting a proposal needs confirmation: use the Accept button on the Docker tab.")
		return
	}
	if pr.SpecError != "" {
		s.setFlash(w, r, "error", "This proposal cannot be accepted: "+pr.SpecError)
		s.redirect(w, r, dockerURL(p.ID))
		return
	}
	_, note, err := s.saveTemplate(ctx, p, pr.Spec, fmt.Sprintf("accepted proposal #%d", id))
	if err != nil {
		f := formData{Values: map[string][]string{}, Errors: formErrors{}}
		if templateProblems(err, f) {
			s.setFlash(w, r, "error", fmt.Sprintf("Proposal #%d cannot be accepted: %s", id, f.Errors["template"]))
			s.redirect(w, r, dockerURL(p.ID))
			return
		}
		s.storeError(w, r, err)
		return
	}
	if err := s.store.DecideTemplateProposal(ctx, p.ID, id, store.ProposalAccepted); err != nil && !errors.Is(err, store.ErrConflict) {
		s.storeError(w, r, err)
		return
	}
	_ = s.store.AddProjectEvent(ctx, p.ID, "info", "docker.proposal_accepted", fmt.Sprintf("Container template proposal #%d accepted", id))
	s.setFlash(w, r, "ok", fmt.Sprintf("Proposal #%d accepted. %s", id, note))
	s.redirect(w, r, dockerURL(p.ID))
}

// migrateTemplates gives every project still on the static_docker or
// container type its container template (issue #143), once per start
// for the projects left: nothing changes on the nodes (same ports, same
// volume); the compose files are committed when the template is next
// saved, and deployments carry them meanwhile.
func (s *Server) migrateTemplates(ctx context.Context) (int, error) {
	ids, err := s.store.LegacyTemplateProjects(ctx)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, id := range ids {
		ok, err := s.store.MigrateLegacyTemplate(ctx, id)
		if err != nil {
			s.log.Warn("container template migration", "project", id, "err", err)
			continue
		}
		if ok {
			n++
			_ = s.store.AddProjectEvent(ctx, id, "info", "docker.migrated",
				"The deployment type became a container template (issue #143): see the Docker tab. Nothing changed on the nodes.")
		}
	}
	return n, nil
}
