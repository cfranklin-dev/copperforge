package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"copperforge/internal/analyze"
	"copperforge/internal/gitrepo"
	"copperforge/internal/llm"
	"copperforge/internal/prompt"
	"copperforge/internal/store"
)

// ---- Claude analysis of a project's repository (issue #18) --------------

// analysisTimeout bounds one analysis: reading the repository plus the model call.
const analysisTimeout = 15 * time.Minute

type analyzeData struct {
	Project   store.Project
	ModelName string
	HasAPIKey bool
}

// handleAnalyzeConfirm asks the person to confirm the model and its API cost
// before an analysis starts. Every way of starting one leads here.
func (s *Server) handleAnalyzeConfirm(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r, "id")
	if !ok {
		s.notFound(w, r)
		return
	}
	p, err := s.store.GetProject(r.Context(), id)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	key, _ := s.APIKey(r.Context())
	s.page(w, r, http.StatusOK, "project_analyze", "projects", "Analyze "+p.Name,
		analyzeData{Project: p, ModelName: analyze.ModelName, HasAPIKey: key != ""})
}

// handleAnalyzeStart starts a confirmed analysis in the background.
func (s *Server) handleAnalyzeStart(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r, "id")
	if !ok {
		s.notFound(w, r)
		return
	}
	p, err := s.store.GetProject(r.Context(), id)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	back := "/projects/" + strconv.FormatInt(id, 10)
	if r.PostFormValue("confirm") != "yes" {
		s.redirect(w, r, back+"/analyze")
		return
	}
	if p.RepoURL == "" {
		s.setFlash(w, r, "error", "Set a repository URL first.")
		s.redirect(w, r, back)
		return
	}
	if key, _ := s.APIKey(r.Context()); key == "" {
		s.setFlash(w, r, "error", llm.ErrNoAPIKey.Error()+".")
		s.redirect(w, r, back)
		return
	}
	switch err := s.startAnalysis(r.Context(), id, false); {
	case errors.Is(err, store.ErrConflict):
		s.setFlash(w, r, "warn", "An analysis of this project is already running.")
	case err != nil:
		s.storeError(w, r, err)
		return
	default:
		_ = s.store.AddProjectEvent(r.Context(), id, "info", "project.analysis_started",
			fmt.Sprintf("%s analysis of project \"%s\" started", analyze.ModelName, p.Name))
		s.setFlash(w, r, "ok", analyze.ModelName+" is analyzing the repository; the project context is replaced when it finishes.")
	}
	s.redirect(w, r, back)
}

// handleAnalysisStatus is polled by the project page while an analysis
// runs. When it is over, the page reloads to show the new context.
func (s *Server) handleAnalysisStatus(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r, "id")
	if !ok {
		s.notFound(w, r)
		return
	}
	p, err := s.store.GetProject(r.Context(), id)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	if p.AnalysisStatus != store.AnalysisRunning {
		w.Header().Set("HX-Refresh", "true")
	}
	s.fragment(w, r, http.StatusOK, "project", "analysis-status", p)
}

// startAnalysis marks the project's analysis as running and runs it in the
// background, detached from the request but stopped by server shutdown.
// With local, it reads Copperforge's own copy of the default branch instead
// of fetching the remote (the refresh after a merge, issue #78). While it
// runs, queued runs of the project wait (store.ClaimNextRun); the engine is
// notified when it ends, whatever the outcome.
func (s *Server) startAnalysis(ctx context.Context, id int64, local bool) error {
	if err := s.store.StartProjectAnalysis(ctx, id); err != nil {
		return err
	}
	s.chatWG.Add(1)
	go func() {
		defer s.chatWG.Done()
		defer s.engine.Notify()
		ctx, cancel := context.WithTimeout(s.chatCtx, analysisTimeout)
		defer cancel()
		name, failure := s.analyzeProject(ctx, id, local)
		bg := context.WithoutCancel(ctx)
		if failure != "" {
			if err := s.store.FailProjectAnalysis(bg, id, failure); err != nil {
				s.log.Error("save analysis failure", "project", id, "err", err)
			}
			_ = s.store.AddProjectEvent(bg, id, "warn", "project.analysis_failed",
				fmt.Sprintf("Analysis of project \"%s\" failed: %s", name, failure))
			return
		}
		_ = s.store.AddProjectEvent(bg, id, "info", "project.analyzed",
			fmt.Sprintf("%s wrote the context of project \"%s\"", analyze.ModelName, name))
	}()
	return nil
}

// analyzeProject re-reads the repository, asks Claude for the project
// context and saves it. It returns the project name for the audit log and,
// on failure, the reason (the existing context is then kept).
func (s *Server) analyzeProject(ctx context.Context, id int64, local bool) (name, failure string) {
	p, proj, err := s.repos.LoadProject(ctx, id)
	if err != nil {
		return "", "could not load the project"
	}
	name = p.Name
	// The repository is always re-read rather than reusing p.Context, which
	// after a first analysis holds Claude's summary instead of the documents.
	// Import holds the project's repository lock: keep the usual 2-minute
	// bound on it so a hung remote cannot block run commits for long.
	ictx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	var imp gitrepo.Imported
	if local {
		imp, err = s.repos.Manager().ReadDefault(ictx, proj)
	} else {
		var hostKey string
		imp, hostKey, err = s.repos.Manager().Import(ictx, proj, true)
		s.repos.PinHostKey(context.WithoutCancel(ctx), id, hostKey)
	}
	cancel()
	if err != nil {
		return name, "could not read the repository: " + err.Error()
	}
	if imp.Empty {
		return name, "the repository is empty; there is nothing to analyze yet"
	}
	notes, err := s.store.AcceptedScopeNotes(ctx, id) // issue #176
	if err != nil {
		return name, "could not load the approved scope changes"
	}
	system, err := analyze.SystemPrompt(time.Now())
	if err != nil {
		return name, err.Error()
	}
	res, err := s.llm.Generate(ctx, llm.Request{
		Model:        llm.Lookup(s.catalog(ctx), analyze.Model),
		System:       system,
		SystemPrefix: analyze.CachePrefix(),
		Prompt:       analyze.Prompt(analyze.Project{Name: p.Name, RepoURL: p.RepoURL, DefaultBranch: p.DefaultBranch, Description: p.Description, ScopeNotes: notes}, imp),
		Effort:       analyze.Effort,
		MaxTokens:    analyze.MaxTokens,
		Fallbacks:    s.fallbacksEnabled(ctx),
	}, nil)
	// Stop reasons are checked before the output is used.
	switch {
	case err != nil && errors.Is(context.Cause(ctx), context.Canceled):
		return name, "interrupted: the server shut down"
	case err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded):
		return name, "timed out after " + analysisTimeout.String()
	case err != nil:
		return name, llm.Describe(err)
	case res.StopReason == "refusal":
		msg := "the model declined to analyze the repository"
		if res.RefusalExplanation != "" {
			msg += ": " + res.RefusalExplanation
		}
		return name, msg
	case res.StopReason == "max_tokens":
		return name, fmt.Sprintf("the analysis hit the %d-token limit and was cut off", analyze.MaxTokens)
	case res.StopReason == "model_context_window_exceeded":
		return name, "the repository material is too large for the model's context window"
	}
	// Action summaries (issue #62) must not end up in the project context.
	desc, projectContext := analyze.Parse(prompt.StripActions(res.Text))
	if strings.TrimSpace(projectContext) == "" {
		return name, "the model returned no context"
	}
	if err := s.store.FinishProjectAnalysis(context.WithoutCancel(ctx), id, projectContext, desc); err != nil {
		return name, "could not save the context: " + err.Error()
	}
	return name, ""
}
