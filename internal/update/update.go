// Package update implements self-update: check GitHub releases, download,
// verify the checksum and the build provenance, atomically replace the
// running binary, and exit for
// systemd to restart into the new version. Application containers are never
// touched (principle 7).
package update

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/windlass-dev/windlass/internal/version"
)

const (
	// DefaultRepo is the repository releases come from unless
	// WINDLASS_UPDATE_REPO names another.
	DefaultRepo = "Sulaiman-Dauda/windlass"
	// DefaultRepoID is GitHub's numeric ID for DefaultRepo. A name can be
	// renamed away and registered again by someone else; the ID cannot, and
	// GitHub keeps it when a repository is transferred.
	DefaultRepoID = "1299760684"
	// movedRepo is the name the repository is planned to move to, matching
	// the Go module path. A release built there is accepted only when its
	// certificate carries the pinned ID, so this name alone trusts nothing.
	movedRepo = "windlass-dev/windlass"
)

// Repo is the name of the GitHub repository releases must have been built in.
// They are fetched by its ID.
var Repo = DefaultRepo

// RepoID is the numeric ID of Repo, from WINDLASS_UPDATE_REPO_ID. Empty means
// DefaultRepoID, which pinnedRepoID allows only while Repo is DefaultRepo.
var RepoID = ""

// pinnedRepoID returns the repository ID a release must have been built from.
// A repository other than the default needs its ID given as well, or every
// update check is refused: trusting a name alone would trust whoever holds
// that name next.
func pinnedRepoID() (string, error) {
	if RepoID == "" {
		if strings.EqualFold(Repo, DefaultRepo) {
			return DefaultRepoID, nil
		}
		return "", fmt.Errorf("WINDLASS_UPDATE_REPO is set to %s, so WINDLASS_UPDATE_REPO_ID must be set too, "+
			"to that repository's numeric ID (gh api repos/%s --jq .id); update checks are refused until it is", Repo, Repo)
	}
	// Parsed and written back so "01299760684" or a trailing space from an
	// env file compares equal to the certificate's "1299760684".
	n, err := strconv.ParseUint(strings.TrimSpace(RepoID), 10, 64)
	if err != nil || n == 0 {
		return "", fmt.Errorf("WINDLASS_UPDATE_REPO_ID is %q, not a numeric GitHub repository ID; update checks are refused until it is fixed", RepoID)
	}
	return strconv.FormatUint(n, 10), nil
}

// repoAPI is the GitHub API address of the update repository, by its pinned
// ID: a name can pass to someone else, and after a transfer it answers only
// through a redirect.
func repoAPI() (string, error) {
	id, err := pinnedRepoID()
	if err != nil {
		return "", err
	}
	return "https://api.github.com/repositories/" + id, nil
}

// CheckRepoConfig reports why update checks would be refused, so the panel
// can say so in its log at startup as well as in Settings.
func CheckRepoConfig() error {
	_, err := pinnedRepoID()
	return err
}

// Token optionally authenticates GitHub API requests. Required when Repo is
// private; a fine-grained PAT with read access to the repository contents is
// enough.
var Token = ""

type Release struct {
	Version     string `json:"version"`
	CurrentVer  string `json:"current_version"`
	UpdateReady bool   `json:"update_available"`
	// ApplySupported is false when Apply would refuse, so the UI can show
	// the new version as information instead of offering a button.
	ApplySupported bool   `json:"apply_supported"`
	Notes          string `json:"notes,omitempty"`

	assetURL    string
	checksumURL string
}

type Service struct {
	logger  *slog.Logger
	dataDir string
	// restart asks the process to shut down gracefully; systemd
	// (Restart=always) brings the new binary up.
	restart func()
	// applying lets one Apply run at a time. A second would download over
	// the file the first has already verified.
	applying sync.Mutex
}

func New(logger *slog.Logger, dataDir string, restart func()) *Service {
	return &Service{logger: logger, dataDir: dataDir, restart: restart}
}

type ghRelease struct {
	TagName string `json:"tag_name"`
	Body    string `json:"body"`
	Assets  []struct {
		Name string `json:"name"`
		URL  string `json:"browser_download_url"`
		// APIURL downloads through the assets API, which is the only path
		// that works for private repositories.
		APIURL string `json:"url"`
	} `json:"assets"`
}

// Check queries the latest release.
func (s *Service) Check(ctx context.Context) (Release, error) {
	rel := Release{CurrentVer: version.Version, ApplySupported: supported()}
	repo, err := repoAPI()
	if err != nil {
		return rel, err
	}

	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		repo+"/releases/latest", nil)
	if err != nil {
		return rel, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	if Token != "" {
		req.Header.Set("Authorization", "Bearer "+Token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return rel, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return rel, fmt.Errorf("github releases for %s (%s): %s", Repo, strings.TrimPrefix(repo, "https://api.github.com/"), resp.Status)
	}

	var gh ghRelease
	if err := json.NewDecoder(resp.Body).Decode(&gh); err != nil {
		return rel, err
	}

	rel.Version = gh.TagName
	rel.Notes = gh.Body
	asset := fmt.Sprintf("windlass-linux-%s", runtime.GOARCH)
	for _, a := range gh.Assets {
		u := a.URL
		if Token != "" {
			u = a.APIURL
		}
		switch a.Name {
		case asset:
			rel.assetURL = u
		case "checksums.txt":
			rel.checksumURL = u
		}
	}
	rel.UpdateReady = Newer(rel.Version, version.Version) && rel.assetURL != ""
	return rel, nil
}

// Newer reports whether release tag latest is a later version than current.
// Parts compare as numbers, so v0.100 is newer than v0.99. A current version
// that does not parse ("dev", a local build) is never offered an update, and
// neither is a tag that does not parse.
func Newer(latest, current string) bool {
	l, ok := parseVersion(latest)
	if !ok {
		return false
	}
	c, ok := parseVersion(current)
	if !ok {
		return false
	}
	for i := 0; i < max(len(l), len(c)); i++ {
		var a, b int
		if i < len(l) {
			a = l[i]
		}
		if i < len(c) {
			b = c[i]
		}
		if a != b {
			return a > b
		}
	}
	return false
}

// parseVersion reads "v0.62" or "0.62.1". Anything after a "-" or "+"
// (a pre-release or build suffix) is dropped.
func parseVersion(v string) ([]int, bool) {
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	if i := strings.IndexAny(v, "-+"); i >= 0 {
		v = v[:i]
	}
	if v == "" {
		return nil, false
	}
	parts := strings.Split(v, ".")
	out := make([]int, 0, len(parts))
	for _, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return nil, false
		}
		out = append(out, n)
	}
	return out, true
}

var ErrNotSupported = errors.New("self-update is only supported for the Linux binary install")

// supported reports whether this install may replace its own binary. Check
// and Apply share it so the UI never offers an update Apply would refuse.
// Container images set WINDLASS_NO_SELF_UPDATE.
func supported() bool {
	return runtime.GOOS == "linux" && os.Getenv("WINDLASS_NO_SELF_UPDATE") == ""
}

// Apply downloads, verifies, and swaps the binary, then restarts.
func (s *Service) Apply(ctx context.Context) error {
	if !supported() {
		return ErrNotSupported
	}
	if !s.applying.TryLock() {
		return errors.New("an update is already being installed")
	}
	// Held for good once the binary is swapped: the restart is on its way.
	installed := false
	defer func() {
		if !installed {
			s.applying.Unlock()
		}
	}()
	rel, err := s.Check(ctx)
	if err != nil {
		return err
	}
	if !rel.UpdateReady {
		return errors.New("no update available")
	}
	if rel.checksumURL == "" {
		return errors.New("release has no checksums.txt; refusing unverified update")
	}

	dir := filepath.Join(s.dataDir, "data", "update")
	newBin, err := s.fetchVerified(ctx, rel, dir)
	if err != nil {
		return err
	}

	// Atomic swap: keep the old binary for one-command rollback.
	self, err := os.Executable()
	if err != nil {
		return err
	}
	self, err = filepath.EvalSymlinks(self)
	if err != nil {
		return err
	}
	prev := self + ".previous"
	os.Remove(prev)
	if err := os.Link(self, prev); err != nil {
		s.logger.Warn("could not keep previous binary", "error", err)
	}
	if err := os.Rename(newBin, self); err != nil {
		// Hardened installs (ProtectSystem=) leave the binary's directory
		// read-only inside the service's mount namespace, so the rename
		// fails with EXDEV or EROFS. Stage the verified binary in the data
		// dir instead; the unit's privileged ExecStartPre hook swaps it
		// into place on restart.
		staged := filepath.Join(dir, "windlass.next")
		os.Remove(staged)
		if err2 := os.Rename(newBin, staged); err2 != nil {
			return fmt.Errorf("swap binary: %w (staging also failed: %v)", err, err2)
		}
		s.logger.Info("update staged; the service manager swaps it in on restart",
			"version", rel.Version, "staged", staged)
	} else {
		s.logger.Info("update installed; restarting", "version", rel.Version)
	}
	installed = true
	go func() {
		time.Sleep(500 * time.Millisecond) // let the HTTP response flush
		s.restart()
	}()
	return nil
}

// fetchVerified downloads the release binary into dir and returns its path
// once it matches checksums.txt and carries build provenance from the release
// workflow. A binary that fails either check is deleted, never left staged.
func (s *Service) fetchVerified(ctx context.Context, rel Release, dir string) (path string, err error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	newBin := filepath.Join(dir, "windlass-"+rel.Version)
	defer func() {
		if err != nil {
			_ = os.Remove(newBin) // a leftover is never run, and the next download replaces it
		}
	}()

	s.logger.Info("downloading update", "version", rel.Version)
	if err := download(ctx, rel.assetURL, newBin); err != nil {
		return "", err
	}

	// checksums.txt catches a broken download.
	sums, err := fetch(ctx, rel.checksumURL)
	if err != nil {
		return "", err
	}
	want := ""
	assetName := "windlass-linux-" + runtime.GOARCH
	for _, line := range strings.Split(string(sums), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && strings.TrimPrefix(fields[1], "*") == assetName {
			want = fields[0]
		}
	}
	if want == "" {
		return "", errors.New("checksum for this platform missing from checksums.txt")
	}
	got, err := fileSHA256(newBin)
	if err != nil {
		return "", err
	}
	if got != want {
		return "", fmt.Errorf("checksum mismatch: got %s want %s", got, want)
	}

	// Build provenance catches a rewritten release. It is checked against
	// the digest of the file on disk, not the one checksums.txt claims.
	a := artifact{name: assetName, sha256: got, tag: rel.Version}
	if err := verifyProvenance(ctx, a, filepath.Join(dir, "sigstore")); err != nil {
		return "", fmt.Errorf("refusing update %s: %w", rel.Version, err)
	}
	s.logger.Info("update verified", "version", rel.Version, "sha256", got)

	if err := os.Chmod(newBin, 0o755); err != nil { //nolint:gosec // G302: it is the executable
		return "", err
	}
	return newBin, nil
}

// authHeaders makes asset requests work against private repositories: the
// assets API returns the binary only with the octet-stream accept type.
func authHeaders(req *http.Request) {
	if Token != "" {
		req.Header.Set("Authorization", "Bearer "+Token)
		req.Header.Set("Accept", "application/octet-stream")
	}
}

func download(ctx context.Context, url, dest string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	authHeaders(req)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download: %s", resp.Status)
	}
	out, err := os.OpenFile(dest, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, resp.Body); err != nil {
		_ = out.Close() // the copy's error is the one to report
		return err
	}
	return out.Close()
}

func fetch(ctx context.Context, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	authHeaders(req)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch: %s", resp.Status)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 1<<20))
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
