package deploy

import (
	"context"
	"fmt"

	"github.com/windlass-dev/windlass/internal/agent"
	"github.com/windlass-dev/windlass/internal/policy"
)

// logPolicy writes the compose policy check's findings to the deploy log.
// They are advice: nothing here can fail the deployment, and what the
// check could not read is logged as a plain line.
func (s *Service) logPolicy(ctx context.Context, deploymentID int64, project string, cfg agent.ResolvedConfig) {
	report := s.projects.Policy(ctx, project, cfg)
	for _, n := range report.Notes {
		s.event(ctx, deploymentID, "log", "policy: "+n)
	}
	for _, f := range report.Findings {
		if f.Level == policy.Suggestion {
			s.event(ctx, deploymentID, "log", "policy suggestion: "+f.Line())
			continue
		}
		s.event(ctx, deploymentID, "warn", "policy: "+f.Line())
	}
	if n := len(report.Silenced); n == 1 {
		s.event(ctx, deploymentID, "log", "policy: 1 finding silenced in .windlass.json")
	} else if n > 1 {
		s.event(ctx, deploymentID, "log", fmt.Sprintf("policy: %d findings silenced in .windlass.json", n))
	}
}
