package deploy

import (
	"context"
	"errors"

	"github.com/windlass-dev/windlass/internal/store/db"
)

var (
	// ErrRestoreInProgress is returned by a deploy, rollback or promotion,
	// or a start or restart, while a restore changes the project.
	ErrRestoreInProgress = errors.New("a restore is running for this project; deploy once it ends")
	// ErrServicesStarting is returned by HoldForRestore while the project's
	// services are being started or restarted outside a deployment.
	ErrServicesStarting = errors.New("the project's services are being started or restarted")
	// ErrStagingCopying is returned by HoldForRestore while a staging's
	// first deployment is still to copy, or copying, the project's data.
	ErrStagingCopying = errors.New("a staging is copying this project's data")
)

// HoldForRestore keeps deployments, and starts and restarts of the
// project's services, from beginning until release is called. It fails
// when one is already running, as a restore must not change files or
// volumes a running deploy reads or a starting container mounts. A deploy
// asked for through DeployOrQueue meanwhile waits, and starts on release
// when the restore put the project in place. When it did not, the project
// may be half restored, so the waiting deploy is dropped and
// deployment.waiting_failed says why: someone checks the project first.
//
// The hold lives in memory: a restart of Windlass ends the restore with it.
func (s *Service) HoldForRestore(ctx context.Context, projectName string) (release func(restored bool), err error) {
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	p, err := s.projects.Get(ctx, projectName)
	if err != nil {
		return nil, err
	}
	if s.restoring[projectName] {
		return nil, ErrRestoreInProgress
	}
	if s.starting[projectName] > 0 {
		return nil, ErrServicesStarting
	}
	active, err := s.q.CountActiveDeployments(ctx, p.ID)
	if err != nil {
		return nil, err
	}
	if active > 0 {
		return nil, ErrDeployInProgress
	}
	// A staging's seed mounts this project's volumes from its own job, so
	// it is not one of this project's deployments.
	seeds, err := s.q.CountActiveSeeds(ctx, db.CountActiveSeedsParams{JobType: JobType, Seed: projectName})
	if err != nil {
		return nil, err
	}
	if seeds > 0 {
		return nil, ErrStagingCopying
	}
	s.restoring[projectName] = true
	after := context.WithoutCancel(ctx)
	return func(restored bool) {
		s.queueMu.Lock()
		delete(s.restoring, projectName)
		w := s.waiting[projectName]
		if !restored {
			delete(s.waiting, projectName)
		}
		s.queueMu.Unlock()
		if restored {
			s.startWaiting(after, projectName)
			return
		}
		if w != nil {
			s.logger.Warn("waiting deploy dropped: the restore failed", "project", projectName,
				"trigger", w.Trigger, "requests", w.Requests)
			s.publish(0, projectName, "deployment.waiting_failed",
				"waiting deploy dropped: the restore did not finish; if it had begun changing files the project may be part restored, so check it, then deploy")
		}
	}, nil
}

// BeginStart marks a start or restart of the project's services outside a
// deployment, so a restore does not begin under it. It fails while a
// restore runs. Deployments are not held back: a restart during a deploy
// was allowed before restores had volumes, and still is.
func (s *Service) BeginStart(projectName string) (done func(), err error) {
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	if s.restoring[projectName] {
		return nil, ErrRestoreInProgress
	}
	s.starting[projectName]++
	return func() {
		s.queueMu.Lock()
		defer s.queueMu.Unlock()
		if s.starting[projectName]--; s.starting[projectName] <= 0 {
			delete(s.starting, projectName)
		}
	}, nil
}

// Restoring reports whether a restore holds the project now. A caller that
// would undo work when DeployFirst refuses checks it first.
func (s *Service) Restoring(projectName string) bool {
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	return s.restoring[projectName]
}

// heldForRestore reports whether a deployment of the project, or one that
// seeds from seedFrom, must not start now. The caller holds queueMu.
func (s *Service) heldForRestore(projectName, seedFrom string) bool {
	return s.restoring[projectName] || (seedFrom != "" && s.restoring[seedFrom])
}
