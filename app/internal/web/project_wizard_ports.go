package web

import (
	"context"
	"math/rand/v2"
	"regexp"
	"strconv"
	"strings"
)

// The wizard's public ports (issue #164): there is no default, so the
// administrator always chooses; a port is checked against its node as soon
// as it (or the node) changes, and Random picks one that is free there.

// wizardPortFields maps each port field to its node field.
var wizardPortFields = map[string]string{"dev_port": "dev_node", "prod_port": "prod_node"}

// randomPortMin and randomPortMax bound Random's ports: above the usual
// service ports and below Linux's ephemeral range.
const (
	randomPortMin = 10000
	randomPortMax = 32000
)

// wizardNode returns the node ID picked in a node field, or 0.
func wizardNode(f formData, field string) int64 {
	id, err := strconv.ParseInt(strings.TrimSpace(f.Values.Get(field)), 10, 64)
	if err != nil || id < 0 {
		return 0
	}
	return id
}

// wizardPortChecks adds an error for each entered port that is not
// available on its picked node (another project's port, or SSH).
func (s *Server) wizardPortChecks(ctx context.Context, f formData) {
	for field, nodeField := range wizardPortFields {
		node := wizardNode(f, nodeField)
		port, err := strconv.Atoi(strings.TrimSpace(f.Values.Get(field)))
		if node == 0 || err != nil || port < 1 || port > 65535 {
			continue
		}
		if msg, err := s.store.NodePortProblem(ctx, node, port, 0); err == nil && msg != "" {
			f.Errors[field] = msg
		}
	}
}

// randomWizardPort sets field to a random port that is free on its picked
// node (any random port in range when no node is picked).
func (s *Server) randomWizardPort(ctx context.Context, f formData, field string) {
	node := wizardNode(f, wizardPortFields[field])
	for range 50 {
		port := randomPortMin + rand.IntN(randomPortMax-randomPortMin+1)
		if node != 0 {
			if msg, err := s.store.NodePortProblem(ctx, node, port, 0); err != nil || msg != "" {
				continue
			}
		}
		f.Values.Set(field, strconv.Itoa(port))
		return
	}
}

// dockerPortField matches a host port field of the Docker tab's service
// form (dockerTab.FieldName "p" i "prod" or "dev").
var dockerPortField = regexp.MustCompile(`^p[0-9]{1,3}_(prod|dev)$`)

// randomDockerPort sets a host port field of the Docker tab's service form
// to a random port free on that environment's node and unused by the
// form's other rows (issue #164).
func (s *Server) randomDockerPort(ctx context.Context, projectID int64, f formData, field string) {
	m := dockerPortField.FindStringSubmatch(field)
	if m == nil {
		return
	}
	cfg, _ := s.store.GetDeployConfig(ctx, projectID)
	node := cfg.ProdNodeID
	if m[1] == "dev" {
		node = cfg.DevNodeID
	}
	inForm := map[string]bool{}
	for k, vs := range f.Values {
		if dockerPortField.MatchString(k) && k != field && len(vs) > 0 {
			inForm[strings.TrimSpace(vs[0])] = true
		}
	}
	for range 50 {
		port := randomPortMin + rand.IntN(randomPortMax-randomPortMin+1)
		if inForm[strconv.Itoa(port)] {
			continue
		}
		if node != 0 {
			if msg, err := s.store.NodePortProblem(ctx, node, port, projectID); err != nil || msg != "" {
				continue
			}
		}
		f.Values.Set(field, strconv.Itoa(port))
		return
	}
}
