package cleanup

import (
	"context"
	"log/slog"
	"time"

	"github.com/windlass-dev/windlass/internal/agent"
)

const (
	// helperAge is how old a helper container must be before it counts as a
	// crash's leftover. Another Windlass can share the Docker daemon, and
	// nothing on a container says whose it is, so a younger one is spared.
	helperAge = 6 * time.Hour
	// sweepTimeout bounds one pass over the containers.
	sweepTimeout = 5 * time.Minute
)

// SweepHelpers removes the helper containers a crash or a restart left
// behind: the ones that copy files and volumes, and a restore check's
// throwaway database, which holds a plain copy of the real one. It makes one
// pass now for the old ones, and one after helperAge for those too young the
// first time, so it also covers Docker being down at startup. Nothing made
// since it was called is touched. It returns after the second pass or when
// ctx ends.
func SweepHelpers(ctx context.Context, docker agent.DockerAgent, logger *slog.Logger) {
	started := time.Now()
	sweepHelpers(ctx, docker, logger, started.Add(-helperAge))
	select {
	case <-ctx.Done():
		return
	case <-time.After(helperAge):
	}
	sweepHelpers(ctx, docker, logger, started)
}

func sweepHelpers(ctx context.Context, docker agent.DockerAgent, logger *slog.Logger, before time.Time) {
	ctx, cancel := context.WithTimeout(ctx, sweepTimeout)
	defer cancel()
	removed, err := docker.RemoveHelpers(ctx, before)
	for _, name := range removed {
		logger.Info("removed a helper container an interrupted job left", "container", name)
	}
	if err != nil {
		logger.Warn("could not remove leftover helper containers", "error", err)
	}
}
