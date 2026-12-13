package web

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"copperforge/internal/analyze"
	"copperforge/internal/compose"
	"copperforge/internal/deploy"
	"copperforge/internal/dotenv"
	"copperforge/internal/gitrepo"
	"copperforge/internal/llm"
	"copperforge/internal/prompt"
	"copperforge/internal/store"
)

// The form of the .env tab (issue #185): the variables that the project's
// .env.example documents, read from the default branch each time the tab is
// shown, so every merge and pull is in it at once and without a model call
// (the user's choice). Both environments use the default branch's file:
// prod's values are needed before the promotion that brings the code.
//
// "Autofill with Claude" adds descriptions, values and the variables the
// file misses. It saves nothing and never sees the saved files. Claude only
// says which secrets are internal; saving the form generates those.

// envField is one variable of an environment's form.
type envField struct {
	Name     string
	Help     string
	Example  string
	Value    string // what the input holds; never a saved value
	Set      bool   // saved already: blank keeps it
	Bool     bool
	Generate bool // offer to generate it
	Ticked   bool // and the offer is accepted
	Note     string
}

// envExample is what the tab knows about the variables.
type envExample struct {
	Files   []string // the example files
	Busy    bool
	Error   string
	Options []dotenv.Option
	Sug     map[string]analyze.EnvVariable
}

// managedEnv reports whether Copperforge sets the variable itself.
func managedEnv(cfg store.DeployConfig, name string) bool {
	return strings.HasPrefix(name, compose.ReservedEnvPrefix) || cfg.DatabaseOn() && slices.Contains(deploy.DBEnvNames, name)
}

// envOptions reads the variables of the project's example files.
func (s *Server) envOptions(p store.Project, cfg store.DeployConfig, wait bool) (files []string, opts []dotenv.Option, err error) {
	docs, err := s.repos.Manager().EnvExamples(p.ID, p.DefaultBranch, wait)
	if err != nil {
		return nil, nil, err
	}
	seen := map[string]bool{}
	for _, f := range docs {
		files = append(files, f.Path)
		for _, o := range dotenv.ParseExample(string(f.Content)) {
			if !seen[o.Name] && !managedEnv(cfg, o.Name) && len(opts) < dotenv.MaxOptions {
				seen[o.Name] = true
				opts = append(opts, o)
			}
		}
	}
	return files, opts, nil
}

// loadEnvExample fills the tab's variables and the autofill's state.
func (s *Server) loadEnvExample(ctx context.Context, p store.Project, cfg store.DeployConfig, t *envTab) {
	x := envExample{Sug: map[string]analyze.EnvVariable{}}
	var err error
	if x.Files, x.Options, err = s.envOptions(p, cfg, false); errors.Is(err, gitrepo.ErrBusy) {
		x.Busy = true
	} else if err != nil {
		s.log.Error("env tab: read the example files", "project", p.ID, "err", err)
		x.Error = "The example .env files could not be read from the repository."
	}
	if job, ok := s.envAutofills.peek(p.ID); ok {
		t.Autofill = &autofillState{Running: !job.done, Done: job.done && job.failure == "", Error: job.failure, Notes: job.sug.Notes}
		for _, v := range job.sug.Variables {
			if managedEnv(cfg, v.Name) {
				continue
			}
			x.Sug[v.Name] = v
			if !slices.ContainsFunc(x.Options, func(o dotenv.Option) bool { return o.Name == v.Name }) {
				x.Options = append(x.Options, dotenv.Option{Name: v.Name})
				if !x.Busy && x.Error == "" {
					t.Undocumented = append(t.Undocumented, v.Name)
				}
			}
		}
	}
	key, _ := s.APIKey(ctx)
	t.CanAutofill, t.AutofillModel = key != "", analyze.ModelName
	t.Example = x
}

// fillEnvForm splits the variables into the ones to fill in and the ones
// an environment has.
func fillEnvForm(v *envPanel, x envExample) {
	set := map[string]bool{}
	for _, ev := range v.Vars {
		set[ev.Name] = !ev.Empty
	}
	for _, o := range x.Options {
		f := envField{Name: o.Name, Help: o.Help, Example: o.Example, Set: set[o.Name],
			Bool: o.Example == "true" || o.Example == "false"}
		if o.Optional {
			f.Note = "optional"
		}
		if sug, ok := x.Sug[o.Name]; ok {
			if sug.Description != "" {
				f.Help = sug.Description
			}
			switch sug.Kind {
			case analyze.EnvGenerate:
				f.Generate, f.Ticked = !f.Set, !f.Set
			case analyze.EnvDefault:
				f.Note = "can stay blank"
			case analyze.EnvExternal:
				f.Note = "yours to fill in"
			case analyze.EnvValue:
				if !f.Set {
					if f.Value = sug.Prod; v.Env == store.EnvDev {
						f.Value = sug.Dev
					}
				}
			}
		}
		// A value that is neither true nor false needs a text field.
		f.Bool = f.Bool && (f.Value == "" || f.Value == "true" || f.Value == "false")
		if f.Set {
			v.Saved = append(v.Saved, f)
		} else {
			v.Missing = append(v.Missing, f)
		}
	}
}

// Form inputs are named after their variable.
const (
	envValuePrefix    = "v_"
	envGeneratePrefix = "g_"
)

// handleEnvForm saves the filled-in variables of an environment at once;
// blank ones are left as they are.
func (s *Server) handleEnvForm(w http.ResponseWriter, r *http.Request) {
	d, env, ok := s.loadEnv(w, r)
	if !ok {
		return
	}
	_ = r.ParseForm()
	values, generate := map[string]string{}, map[string]bool{}
	var names []string
	for key := range r.PostForm {
		if name, ok := strings.CutPrefix(key, envValuePrefix); ok {
			if v := dotenv.Normalize(r.PostForm.Get(key)); strings.TrimSpace(v) != "" {
				values[name] = v
				names = append(names, name)
			}
		}
		if name, ok := strings.CutPrefix(key, envGeneratePrefix); ok && r.PostForm.Get(key) == "yes" {
			generate[name] = true
		}
	}
	for name := range generate {
		if values[name] == "" {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	back := func(msg string, offer bool) {
		s.renderEnvTab(w, r, d, http.StatusUnprocessableEntity, env, func(p *envPanel) {
			p.Error, p.OfferReplace = msg, offer
			// Keep what was typed, also for variables the tab no longer
			// lists (the repository is busy, or a merge removed them).
			for _, name := range names {
				one := func(f envField) bool { return f.Name == name }
				if !slices.ContainsFunc(p.Missing, one) && !slices.ContainsFunc(p.Saved, one) {
					p.Missing = append(p.Missing, envField{Name: name, Generate: generate[name]})
				}
			}
			for _, list := range [][]envField{p.Missing, p.Saved} {
				for i := range list {
					f := &list[i]
					f.Value, f.Ticked = values[f.Name], generate[f.Name]
					f.Bool = f.Bool && (f.Value == "" || f.Value == "true" || f.Value == "false")
				}
			}
		})
	}
	if len(names) == 0 {
		back("Fill in at least one variable.", false)
		return
	}
	if len(names) > dotenv.MaxOptions {
		back(fmt.Sprintf("Save at most %d variables at once.", dotenv.MaxOptions), false)
		return
	}
	if r.PostFormValue("replace") != "yes" {
		if msg := s.unseenNodeFile(r.Context(), d.Project.ID, env); msg != "" {
			back(msg, true)
			return
		}
	}
	msg, err := s.saveEnv(r, d.Project, env, func(old store.EnvFile) (string, error) {
		entries, err := dotenv.Parse(old.Content)
		if err != nil {
			return "", err
		}
		has := map[string]bool{}
		for _, e := range entries {
			has[e.Name] = !e.Empty()
		}
		text := old.Content
		for _, name := range names {
			v := values[name]
			if v == "" {
				if has[name] { // saved meanwhile: never replace a secret in use
					continue
				}
				if v, err = randomSecret(); err != nil {
					return "", err
				}
			}
			if text, err = dotenv.Set(text, name, v); err != nil {
				return "", fmt.Errorf("%s: %w", clipText(name, 60), err)
			}
		}
		return text, nil
	})
	switch {
	case err != nil:
		s.storeError(w, r, err)
	case msg != "":
		back(msg, false)
	default:
		s.setFlash(w, r, "ok", "Saved in the "+env+" .env: "+clipText(strings.Join(names, ", "), 300)+".")
		s.redirect(w, r, envURL(d.Project.ID, env))
	}
}

// randomSecret returns 32 random bytes in hex.
func randomSecret() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// handleEnvAutofill starts the autofill (confirmed); the tab polls
// handleEnvAutofillPoll until the suggestion is in both forms.
func (s *Server) handleEnvAutofill(w http.ResponseWriter, r *http.Request) {
	d, ok := s.loadProjectTab(w, r, "env")
	if !ok || !s.confirmed(w, r, "The .env autofill") {
		return
	}
	ctx := r.Context()
	p := d.Project
	if key, _ := s.APIKey(ctx); key == "" {
		s.setFlash(w, r, "error", "The autofill needs an Anthropic API key.")
		s.redirect(w, r, "/projects/"+itoa64(p.ID)+"/env")
		return
	}
	if job, started := s.envAutofills.start(p.ID, nil); started {
		_ = s.store.AddProjectEvent(ctx, p.ID, "info", "env.autofill_started", analyze.ModelName+" is describing the .env variables")
		ectx := context.WithoutCancel(ctx) // events keep the actor (issue #96)
		s.chatWG.Add(1)
		go func() {
			defer s.chatWG.Done()
			actx, cancel := context.WithTimeout(s.chatCtx, analyze.EnvTimeout)
			defer cancel()
			sug, failure := s.suggestEnv(actx, p.ID)
			s.envAutofills.finish(job, sug, failure)
			if failure != "" {
				_ = s.store.AddProjectEvent(ectx, p.ID, "warn", "env.autofill_failed", "The .env autofill failed: "+failure)
				return
			}
			_ = s.store.AddProjectEvent(ectx, p.ID, "info", "env.autofilled", fmt.Sprintf("%s described %d .env variables; nothing was saved", analyze.ModelName, len(sug.Variables)))
		}()
	}
	s.redirect(w, r, "/projects/"+itoa64(p.ID)+"/env")
}

// handleEnvAutofillPoll answers 204 (no swap) while the autofill runs, then
// the tab with its result.
func (s *Server) handleEnvAutofillPoll(w http.ResponseWriter, r *http.Request) {
	if id, ok := pathID(r, "id"); ok && s.envAutofills.running(id) {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	s.handleProjectEnv(w, r)
}

// handleEnvAutofillDiscard forgets the suggestions, which otherwise stay
// (in memory) so that filling in one environment keeps the other's.
func (s *Server) handleEnvAutofillDiscard(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r, "id")
	if !ok {
		s.notFound(w, r)
		return
	}
	s.envAutofills.drop(id)
	s.redirect(w, r, "/projects/"+itoa64(id)+"/env")
}

// suggestEnv asks Claude about the project's variables. On failure it
// returns the reason.
func (s *Server) suggestEnv(ctx context.Context, id int64) (analyze.EnvSuggestion, string) {
	var none analyze.EnvSuggestion
	p, proj, err := s.repos.LoadProject(ctx, id)
	if err != nil {
		return none, "could not load the project"
	}
	rctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	m := s.repos.Manager()
	imp, err := m.ReadSandboxMaterial(rctx, proj)
	switch {
	case err != nil:
		return none, "could not read the repository: " + err.Error()
	case imp.Empty:
		return none, "Copperforge's copy of the repository has nothing on branch " + p.DefaultBranch + " yet"
	}
	examples, err := m.EnvExamples(id, p.DefaultBranch, true)
	if err != nil {
		return none, "could not read the repository: " + err.Error()
	}
	tree, err := m.ReadTree(rctx, id, imp.Commit, analyze.EnvMaxFile, analyze.EnvMaxTree)
	if err != nil {
		return none, "could not read the repository: " + err.Error()
	}
	res, err := s.llm.Generate(ctx, llm.Request{
		Model:        llm.Lookup(s.catalog(ctx), analyze.Model),
		System:       analyze.EnvSystemPrompt(prompt.Project{Name: p.Name, Context: p.Context, Deployment: s.store.DeploymentNote(ctx, id)}),
		SystemPrefix: analyze.CachePrefix(),
		Prompt:       analyze.EnvPrompt(analyze.Project{Name: p.Name}, imp, examples, analyze.EnvReads(tree.Files)),
		Effort:       analyze.EnvEffort,
		MaxTokens:    analyze.EnvMaxTokens,
		OutputSchema: analyze.EnvSchema(),
		Fallbacks:    s.fallbacksEnabled(ctx),
	}, nil)
	if failure := autofillFailure(ctx, res, err, analyze.EnvTimeout, analyze.EnvMaxTokens); failure != "" {
		return none, failure
	}
	sug, err := analyze.ParseEnv(res.Text)
	if err != nil {
		return none, err.Error()
	}
	return sug, ""
}

// envAfterMerge reports the variables a change of the default branch added
// to the example files and that an environment still lacks. It calls no
// model and never fails the merge.
func (s *Server) envAfterMerge(ctx context.Context, projectID int64) string {
	bg := context.WithoutCancel(ctx)
	fail := func(err error) string {
		s.log.Error("env after merge", "project", projectID, "err", err)
		return ""
	}
	p, err := s.store.GetProject(bg, projectID)
	if err != nil {
		return fail(err)
	}
	cfg, err := s.store.GetDeployConfig(bg, projectID)
	if err != nil {
		return fail(err)
	}
	_, opts, err := s.envOptions(p, cfg, true)
	if err != nil {
		return fail(err)
	}
	names := make([]string, len(opts))
	for i, o := range opts {
		names[i] = o.Name
	}
	before, err := s.store.SwapEnvExampleNames(bg, projectID, names)
	if err != nil {
		return fail(err)
	}
	saved := map[string]int{} // environments that have the variable
	for _, env := range []string{store.EnvProd, store.EnvDev} {
		f, err := s.store.GetEnvFile(bg, projectID, env)
		if errors.Is(err, store.ErrNotFound) {
			continue
		} else if err != nil {
			return fail(err)
		}
		entries, _ := dotenv.Parse(f.Content)
		for _, n := range dotenv.Names(entries) {
			saved[n]++
		}
	}
	var added []string
	for _, n := range names {
		if !slices.Contains(before, n) && saved[n] < 2 {
			added = append(added, n)
		}
	}
	if len(added) == 0 {
		return ""
	}
	list := clipText(strings.Join(added, ", "), 600)
	_ = s.store.AddProjectEvent(bg, projectID, "info", "env.new_variables", "New in .env.example, to fill in on the .env tab: "+list)
	return "New environment variables to fill in on the project's .env tab: " + list + "."
}
