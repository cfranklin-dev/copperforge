package web

import (
	"context"

	"copperforge/internal/store"
)

// A project's addresses (issue #163), shown next to its title on every tab
// and on the deployment page (issue #167); store.ProjectAddresses builds
// them.

// projectURL is one address of an environment.
type projectURL = store.AppURL

// envURLs is an environment's addresses.
type envURLs = store.EnvURLs

// projectURLs returns the addresses of the project's prod and dev apps,
// prod first.
func (s *Server) projectURLs(ctx context.Context, projectID int64) []envURLs {
	return s.store.ProjectAddresses(ctx, projectID)
}

// deploymentURLs returns the addresses of the environment a deployment went
// to (issue #167), when it went to the node that environment still uses.
func (s *Server) deploymentURLs(ctx context.Context, d store.Deployment) []projectURL {
	cfg, err := s.store.GetDeployConfig(ctx, d.ProjectID)
	if err != nil || d.NodeID == 0 || cfg.NodeFor(d.Env) != d.NodeID {
		return nil
	}
	return s.store.EnvAddresses(ctx, d.ProjectID, d.Env)
}
