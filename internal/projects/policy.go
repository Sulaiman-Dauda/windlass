package projects

import (
	"context"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/windlass-dev/windlass/internal/agent"
	"github.com/windlass-dev/windlass/internal/policy"
)

// maxPolicyFile is the most of one compose file the policy check reads:
// 1 MiB, the panel's own cap on a file written through its editor. A
// hand-written compose file is a few kilobytes; anything larger is skipped
// with a note rather than read into memory on every deploy.
const maxPolicyFile = 1 << 20

// gitTrackedTimeout bounds the git ls-files call. Deploys and API reads
// carry no deadline of their own, and a slow disk must not hold either.
var gitTrackedTimeout = 10 * time.Second

// Policy runs the compose policy check on project, whose resolved compose
// file is cfg. It reads the compose files Compose loaded, asks Git whether
// a Git project's checkout tracks a .env, and silences what .windlass.json's
// policy.allow names. The manifest is read here, where the rest of the
// panel reads it. It never fails: what it could not read becomes a note in
// the report, and the rest of the check stands.
func (s *Service) Policy(ctx context.Context, project string, cfg agent.ResolvedConfig) policy.Report {
	var notes []string
	var files []policy.File
	if len(cfg.Files) == 0 {
		notes = append(notes, "No compose file was named, so none was checked for keys.")
	}
	for _, name := range cfg.Files {
		f, why := s.readPolicyFile(ctx, project, cfg.WorkingDir, name)
		if why != "" {
			notes = append(notes, why)
			continue
		}
		files = append(files, f)
	}
	findings := policy.Check(cfg, files)

	// No manifest, or one that does not parse, silences nothing and is
	// not a Git project.
	m, err := s.readManifest(ctx, project)
	if err != nil {
		m = Manifest{}
	}
	if m.Source == "git" && m.GitRepo != "" {
		gitCtx, cancel := context.WithTimeout(ctx, gitTrackedTimeout)
		tracked, err := s.agent.Host().GitTracked(gitCtx, project, ".env")
		cancel()
		switch {
		case errors.Is(err, context.DeadlineExceeded):
			notes = append(notes, fmt.Sprintf("Git took over %s to list its files, so a tracked .env was not looked for.", gitTrackedTimeout))
		case err != nil:
			s.logger.Warn("policy check: git ls-files", "project", project, "error", err)
			notes = append(notes, "Git could not list its files, so a tracked .env was not looked for.")
		}
		findings = append(findings, policy.TrackedEnv(tracked)...)
	}
	var allow []string
	if m.Policy != nil {
		allow = m.Policy.Allow
	}
	r := policy.Apply(findings, allow)
	if notes != nil {
		r.Notes = notes
	}
	return r
}

// readPolicyFile reads one compose file of project, named relative to the
// project directory. It refuses one outside the directory or over
// maxPolicyFile, and on failure returns a note that names the file and the
// kind of failure. The raw error, which can hold host paths, goes to the
// server log only, as notes reach every role.
func (s *Service) readPolicyFile(ctx context.Context, project, dir, name string) (policy.File, string) {
	rel := name
	if filepath.IsAbs(name) {
		r, err := filepath.Rel(dir, name)
		if dir == "" || err != nil || r == ".." || strings.HasPrefix(r, "../") {
			return policy.File{}, "A compose file outside the project directory was not checked for keys."
		}
		rel = r
	}
	rel = filepath.ToSlash(filepath.Clean(rel))
	unreadable := func(err error) (policy.File, string) {
		s.logger.Warn("policy check: read compose file", "project", project, "file", rel, "error", err)
		return policy.File{}, rel + " could not be read, so it was not checked for keys."
	}
	entries, err := s.agent.FS().List(ctx, project, path.Dir(rel))
	if err != nil {
		return unreadable(err)
	}
	i := slices.IndexFunc(entries, func(e agent.FileInfo) bool { return e.Name == path.Base(rel) && !e.IsDir })
	switch {
	case i < 0:
		return policy.File{}, rel + " was not found, so it was not checked for keys."
	case entries[i].Size > maxPolicyFile:
		return policy.File{}, fmt.Sprintf("%s is over %d MiB, so it was not checked for keys.", rel, maxPolicyFile>>20)
	}
	data, err := s.agent.FS().ReadFile(ctx, project, rel)
	if err != nil {
		return unreadable(err)
	}
	return policy.File{Name: rel, Data: data}, ""
}
