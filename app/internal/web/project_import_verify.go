package web

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
	"time"

	"copperforge/internal/compose"
	"copperforge/internal/deploy"
	"copperforge/internal/gitrepo"
	"copperforge/internal/llm"
	"copperforge/internal/profile"
	"copperforge/internal/store"
)

// import_verify (issue #170): the importer's proof that its rework works.
// One call commits the step's staged changes to the run branch, runs the
// test command the administrator confirmed in the step's test container,
// and, when the tests pass (or there are none, or the administrator chose
// to ignore failing tests, issue #186), deploys that commit to the
// dev node through the normal pipeline with the security review
// (store.TriggerDevAgent: never unreviewed) and its health check. Each call
// is recorded (import_verifications); the import page offers the merge
// only when the run branch's tip is a commit that passed.

// maxImportVerifies is the verifications per run: the first and 3 retries
// (the administrator's choice).
const maxImportVerifies = 4

var importVerifyDef = llm.Tool{
	Name: profile.VerifyTool,
	Description: "Verify your rework: commit your staged changes to this run's branch, run the confirmed test command in the test container, " +
		"then deploy that commit to the dev node (security review first) and wait for its health check. Returns each part's result. " +
		fmt.Sprintf("At most %d calls per run; call it when you believe the work is complete, and again after fixing what it reports.", maxImportVerifies),
	Properties: map[string]any{},
}

// deployPoll is how often a waiting tool checks a deployment (the
// pipeline's poll in tests).
func (s *Server) deployPoll() time.Duration {
	if p := s.deployer.Poll; p > 0 && p < 2*time.Second {
		return p
	}
	return 2 * time.Second
}

// importNote is the import_verify line of the dev node instructions.
func (d *devNodeSession) importNote() string {
	if d.importRun == nil {
		return ""
	}
	return fmt.Sprintf("\n- %s commits your staged changes, runs the confirmed test command in the test container and deploys the commit to the dev node with its health check (at most %d per run).",
		profile.VerifyTool, maxImportVerifies)
}

// importVerify runs one verification.
func (d *devNodeSession) importVerify(ctx context.Context) llm.ToolResult {
	run := *d.importRun
	bg := context.WithoutCancel(ctx)
	n, err := d.s.store.RunVerifications(bg, run.ID)
	if err != nil {
		return llm.ToolResult{Content: "count verifications: " + err.Error(), IsError: true}
	}
	if n >= maxImportVerifies {
		return llm.ToolResult{Content: fmt.Sprintf("This run has used its %d verifications. Stop here and report what still fails; the administrator can continue in a new run.", maxImportVerifies), IsError: true}
	}
	imp, err := d.s.store.GetImport(bg, d.projectID)
	if err != nil {
		return llm.ToolResult{Content: "the project's import could not be loaded", IsError: true}
	}
	// 1. Commit the staged changes to the run branch.
	commitNote, err := d.s.repos.CommitRun(bg, run.ID, fmt.Sprintf("chore: rework for Copperforge (verification %d)", n+1))
	if err != nil {
		return llm.ToolResult{Content: "Committing your changes failed: " + err.Error(), IsError: true}
	}
	commit, err := d.s.repos.Manager().DefaultTip(d.projectID, gitrepo.RunBranch(run.ID))
	if err == nil && commit == "" {
		// Nothing committed yet (the repository needed no change):
		// verify the commit the run started from.
		commit = run.RepoBase
		if commit == "" {
			commit, err = d.s.repos.Manager().DefaultTip(d.projectID, d.project.DefaultBranch)
		}
	}
	if err != nil || commit == "" {
		return llm.ToolResult{Content: "Could not find the commit to verify.", IsError: true}
	}
	// A reconcile (issue #178) is tested with the container template it
	// proposes, carried by the deployment itself.
	var trial store.Deployment
	tmpl := d.s.deployer.Template(bg, d.projectID, d.cfg)
	if imp.Reconcile() {
		trial.TrialHealthURL = imp.HealthURL
		if imp.ProposalID != 0 {
			pr, err := d.s.store.GetTemplateProposal(bg, d.projectID, imp.ProposalID)
			if err != nil || pr.SpecError != "" {
				return llm.ToolResult{Content: "The proposed container template could not be loaded: propose it again.", IsError: true}
			}
			tmpl, trial.TrialTemplate = &pr.Spec, pr.Spec.JSON()
		}
	}
	v := store.ImportVerification{ProjectID: d.projectID, RunID: run.ID, Commit: commit, ProposalID: imp.ProposalID, Tests: store.TestsSkipped, Deploy: "not run"}
	var b strings.Builder
	fmt.Fprintf(&b, "Verification %d of %d, commit %s. %s\n", n+1, maxImportVerifies, shortSHA(commit), firstLine(commitNote))

	// 2. The project's own tests. A confirmed test command that cannot
	// run fails the verification: the administrator chose it as the bar.
	if strings.TrimSpace(imp.TestCommand) == "" {
		b.WriteString("\nTests: skipped (no test command was confirmed).\n")
	} else if image, reason := d.importTests(bg, commit, tmpl); reason != "" {
		v.Tests, v.Detail = store.TestsFailed, "the confirmed tests could not run: "+reason
		fmt.Fprintf(&b, "\nTests: COULD NOT RUN: %s.\n", reason)
	} else {
		res, exit := d.execTest(ctx, testInput{Command: imp.TestCommand, Image: image, Timeout: deploy.TestMaxTimeout})
		v.TestsOutput = capTail(res.Content, 4000)
		if exit == "0" {
			v.Tests = store.TestsPassed
			b.WriteString("\nTests: passed.\n")
		} else {
			v.Tests, v.Detail = store.TestsFailed, "the tests failed; the commit was not deployed"
			fmt.Fprintf(&b, "\nTests: FAILED (image %s).\n%s\n", image, res.Content)
		}
	}
	testsIgnored := false
	if v.Tests == store.TestsFailed {
		if !imp.IgnoreTests {
			b.WriteString("\nDeployment: not started, because the tests failed. Fix them and verify again.")
			return d.recordVerification(bg, v, b.String())
		}
		// The administrator chose to go on without passing tests (issue
		// #186): the deployment and its health check decide.
		testsIgnored = true
		b.WriteString("\nThe administrator chose to ignore failing tests for this import, so the commit is deployed anyway. Still fix the tests if you can.\n")
	}

	// 3. A reviewed dev deployment of the commit, with its health check.
	cfg, err := d.s.store.GetDeployConfig(bg, d.projectID)
	if err != nil {
		return llm.ToolResult{Content: "the deployment settings could not be loaded", IsError: true}
	}
	if imp.Reconcile() && d.reconcileGone(bg, run.ID) {
		return llm.ToolResult{Content: "The reconcile was discarded: nothing was deployed. Stop here.", IsError: true}
	}
	id, err := d.s.startDeploymentWith(bg, d.project, cfg, store.Deployment{Commit: commit, Branch: gitrepo.RunBranch(run.ID),
		Trigger: store.TriggerDevAgent, Env: store.EnvDev, TrialTemplate: trial.TrialTemplate, TrialHealthURL: trial.TrialHealthURL})
	switch {
	case errors.Is(err, store.ErrConflict):
		v.Deploy, v.Detail = store.DeployFailed, "another deployment of the project was running"
		b.WriteString("\nDeployment: another deployment of this project is running, so this one could not start. Wait a little (check with dev_node_check) and verify again.")
		return d.recordVerification(bg, v, b.String())
	case err != nil:
		v.Deploy, v.Detail = store.DeployFailed, err.Error()
		fmt.Fprintf(&b, "\nDeployment: could not start: %s", err)
		return d.recordVerification(bg, v, b.String())
	}
	if imp.Reconcile() && d.reconcileGone(bg, run.ID) {
		// Discarded just now: the dev branch's deployment follows this one.
		_, _ = d.s.devDeploy(bg, d.projectID, false)
	}
	v.DeploymentID = id
	dep, res, ended := d.waitDeployment(ctx, id)
	if !ended {
		v.Deploy, v.Detail = store.DeployFailed, "did not end in time"
		b.WriteString("\n" + res.Content)
		return d.recordVerification(bg, v, b.String())
	}
	v.Deploy = dep.Status
	b.WriteString("\n" + d.deployResult(dep).Content)
	if cfg.DevHealthURL == "" && trial.TrialHealthURL == "" {
		b.WriteString("\nNo health check URL is set, so only the deployment itself was checked.")
	}
	v.Passed = dep.Status == store.DeploySucceeded
	switch {
	case !v.Passed:
		v.Detail = "the dev deployment " + dep.Status
	case testsIgnored:
		v.Detail = "the tests failed; ignored as the administrator chose"
	}
	return d.recordVerification(bg, v, b.String())
}

// reconcileGone reports whether the reconcile runID works for was discarded
// (issue #178).
func (d *devNodeSession) reconcileGone(ctx context.Context, runID int64) bool {
	imp, err := d.s.store.GetImport(ctx, d.projectID)
	return err != nil || !imp.Reconcile() || !imp.Locked || (imp.RunID != 0 && imp.RunID != runID)
}

// importTests readies the step's test container for the confirmed test
// command and returns the image it starts from, or why it cannot run. The
// image comes from the verified commit (the rework may have just written
// the Dockerfile): a build service's first FROM line, its build stage,
// else the first image TestImages finds. A container started earlier in
// the step keeps its own image.
func (d *devNodeSession) importTests(ctx context.Context, commit string, t *compose.Template) (string, string) {
	cfg, err := d.s.store.GetDeployConfig(ctx, d.projectID)
	if err != nil {
		return "", "the deployment settings could not be loaded"
	}
	if !cfg.TestContainers {
		return "", "test containers are not allowed for this project (Deploy tab)"
	}
	read := func(name string) ([]byte, error) { return d.s.repos.Manager().ReadAt(d.projectID, commit, name) }
	image := importTestImage(t, read)
	if image == "" {
		return "", "neither the container template nor the Dockerfile at " + shortSHA(commit) + " names an image to run the tests in"
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.tests == nil {
		d.tests = &testSession{run: *d.importRun, stepID: d.importStep, nodeID: cfg.DevNodeID, images: []string{image}}
	}
	d.tests.mu.Lock()
	defer d.tests.mu.Unlock()
	if !slices.Contains(d.tests.images, image) {
		d.tests.images = append(d.tests.images, image)
	}
	return image, ""
}

// importTestImage picks the image the import's tests run in.
func importTestImage(t *compose.Template, read func(string) ([]byte, error)) string {
	if t == nil {
		return ""
	}
	for _, sv := range t.Services {
		if sv.Source != compose.SourceBuild {
			continue
		}
		df := cmp.Or(sv.Dockerfile, "Dockerfile")
		b, err := read(path.Clean(path.Join(cmp.Or(sv.Context, "."), df)))
		if err != nil {
			continue
		}
		for _, img := range deploy.DockerfileBases(b) {
			if deploy.ValidTestImage(img) {
				return img
			}
		}
	}
	if imgs := deploy.TestImages(t, read); len(imgs) > 0 {
		return imgs[0]
	}
	return ""
}

// recordVerification saves v and ends the tool result with its verdict.
func (d *devNodeSession) recordVerification(ctx context.Context, v store.ImportVerification, text string) llm.ToolResult {
	if _, err := d.s.store.AddImportVerification(ctx, v); err != nil {
		d.s.log.Error("record import verification", "project", d.projectID, "err", err)
	}
	verdict := "PASSED: the tests and the dev deployment succeeded. Finish with your report."
	if v.Passed && v.Tests == store.TestsFailed {
		verdict = "PASSED: the dev deployment succeeded; the tests failed, which the administrator chose to ignore. Fix them if you can, otherwise finish with your report and say which tests fail."
	}
	if !v.Passed {
		verdict = "FAILED: " + v.Detail + ". Fix the cause and verify again, or stop and report when you are out of verifications."
	}
	_ = d.s.store.AddProjectEvent(ctx, d.projectID, map[bool]string{true: "info", false: "warn"}[v.Passed], "project.import_verified",
		fmt.Sprintf("Verification of %s: tests %s, deployment %s", shortSHA(v.Commit), v.Tests, v.Deploy))
	return llm.ToolResult{Content: text + "\n\nVerdict: " + verdict, Summary: "verification " + map[bool]string{true: "passed", false: "failed"}[v.Passed]}
}
