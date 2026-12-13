package web

import (
	"context"
	"fmt"
	"net/http"
	"strconv"

	"copperforge/internal/store"
)

// The Approvals needed page (issue #194): everything that waits for an
// administrator, each linking to the page where it is decided.

// approvalRow is one entry.
type approvalRow struct {
	store.Approval
	What string // what it is
	Ask  string // what the administrator decides
	URL  string
}

// approvalRowOf describes an approval and links it.
func approvalRowOf(a store.Approval) approvalRow {
	row := approvalRow{Approval: a}
	project := "/projects/" + itoa64(a.ProjectID)
	id := itoa64(a.ID)
	switch a.Kind {
	case store.ApprovalRun:
		row.What, row.Ask, row.URL = "Run #"+id, "Approve or reject the next step", "/runs/"+id
	case store.ApprovalDeployment:
		row.What, row.Ask, row.URL = "Deployment #"+id, "The security review blocked it: fix the findings, or deploy anyway", "/deployments/"+id
		row.Title = "to " + a.Title
	case store.ApprovalTicketScope:
		row.What, row.Ask, row.URL = "Ticket #"+id, "It may go against the project context: approve or decline it", "/tickets/"+id
	case store.ApprovalScopeChange:
		row.What, row.Ask, row.URL = "Context change", "Accept or reject the change to the project context", project+"/scope/"+id
	case store.ApprovalTemplate:
		row.What, row.Ask, row.URL = "Container proposal", "Accept or reject the proposed containers", project+"/docker"
	case store.ApprovalImport:
		row.What, row.URL = "Import", project+"/import"
	case store.ApprovalReconcile:
		row.What, row.URL = "Reconcile", project+"/reconcile"
	case store.ApprovalNode:
		row.What, row.Ask, row.URL = "Node", "Approve the node before Copperforge uses it", "/nodes/"+id
	}
	if a.Kind == store.ApprovalImport || a.Kind == store.ApprovalReconcile {
		row.Title = ""
		switch a.Title { // the phase
		case store.ImportConnect:
			row.Ask = "The repository could not be read: check its access"
		case store.ImportQuestions:
			row.Ask = "Answer the analysis's questions, or analyze again"
		case store.ImportReady:
			row.Ask = "Confirm the settings and start"
		case store.ImportMerged:
			row.Ask = "Check the app on dev and confirm"
		default:
			row.Ask = "Review the result"
		}
	}
	return row
}

// approvals lists what waits for an administrator; projectID 0 = everything.
func (s *Server) approvals(ctx context.Context, projectID int64) ([]approvalRow, error) {
	as, err := s.store.PendingApprovals(ctx, projectID)
	if err != nil {
		return nil, err
	}
	out := make([]approvalRow, 0, len(as))
	for _, a := range as {
		out = append(out, approvalRowOf(a))
	}
	return out, nil
}

type approvalsData struct {
	Rows    []approvalRow
	Project *store.Project // only this project's
}

func (s *Server) handleApprovals(w http.ResponseWriter, r *http.Request) {
	var d approvalsData
	title := "Approvals needed"
	if id, err := strconv.ParseInt(r.URL.Query().Get("project_id"), 10, 64); err == nil && id > 0 {
		p, err := s.store.GetProject(r.Context(), id)
		if err != nil {
			s.storeError(w, r, err)
			return
		}
		d.Project = &p
		title = fmt.Sprintf("%s · %s", title, p.Name)
	}
	var pid int64
	if d.Project != nil {
		pid = d.Project.ID
	}
	var err error
	if d.Rows, err = s.approvals(r.Context(), pid); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.page(w, r, http.StatusOK, "approvals", "approvals", title, d)
}
