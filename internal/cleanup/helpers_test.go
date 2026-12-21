package cleanup

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/windlass-dev/windlass/internal/agent/fake"
)

func helperPass(before time.Time) string {
	return "docker.removehelpers(" + before.UTC().Format(time.RFC3339) + ")"
}

// Two passes: the first spares what may be another Windlass's work, the
// second takes everything made before this start, and nothing made since.
// Docker being down for the first does not stop the second.
func TestSweepHelpersPasses(t *testing.T) {
	for _, down := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			f := fake.New()
			if down {
				f.Fail["docker.removehelpers"] = errors.New("cannot connect to Docker")
			}
			start := time.Now()
			SweepHelpers(context.Background(), f.Docker(), slog.New(slog.DiscardHandler))
			if want := []string{helperPass(start.Add(-helperAge)), helperPass(start)}; !slices.Equal(f.Calls, want) {
				t.Errorf("passes = %v, want %v", f.Calls, want)
			}
			if took := time.Since(start); took != helperAge {
				t.Errorf("second pass after %s, want %s", took, helperAge)
			}
		})
	}
}

// Stopping the panel an hour in ends the wait, with the first pass long done.
func TestSweepHelpersStopsWithThePanel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := fake.New()
		start := time.Now()
		ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
		defer cancel()
		SweepHelpers(ctx, f.Docker(), slog.New(slog.DiscardHandler))
		if want := []string{helperPass(start.Add(-helperAge))}; !slices.Equal(f.Calls, want) {
			t.Errorf("passes = %v, want %v", f.Calls, want)
		}
		if took := time.Since(start); took != time.Hour {
			t.Errorf("returned after %s, want an hour", took)
		}
	})
}
