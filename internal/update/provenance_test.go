package update

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	in_toto "github.com/in-toto/attestation/go/v1"
	"github.com/sigstore/sigstore-go/pkg/fulcio/certificate"
	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore-go/pkg/verify"

	"github.com/windlass-dev/windlass/internal/version"
)

// The attestation GitHub holds for the v0.60 linux/amd64 release binary, and
// the SHA-256 of that binary. Verified offline against a snapshot of
// Sigstore's keys: the certificate is judged at the time the transparency
// log recorded the signature, so the fixture does not expire.
const (
	v060Digest       = "8ae64a5bd0d4a6137682993769f5564fbe1c7453e62d0ff2da0bcf864fe0edc8"
	v060Asset        = "windlass-linux-amd64"
	v060ArmDigest    = "93684078d6791b9bdc3027b0389df1adcea20672cce18aa08c9dc7fca2616276"
	v060ArmAsset     = "windlass-linux-arm64"
	v060Tag          = "v0.60"
	v060Attestations = "testdata/v0.60-linux-amd64.attestations.json"
)

// verifyV060 checks a digest as the linux/amd64 asset of a release.
func verifyV060(digest, tag string) error {
	return verifyProvenance(context.Background(), artifact{name: v060Asset, sha256: digest, tag: tag}, "")
}

func snapshotRoot(t *testing.T) {
	t.Helper()
	b, err := os.ReadFile("testdata/trusted_root.json")
	if err != nil {
		t.Fatal(err)
	}
	prev := trustedRoot
	trustedRoot = func(context.Context, string) (root.TrustedMaterial, error) {
		return root.NewTrustedRootFromJSON(b)
	}
	t.Cleanup(func() { trustedRoot = prev })
}

func setRepo(t *testing.T, repo string) {
	t.Helper()
	setRepoID(t, repo, "")
}

// setRepoID sets the update repository and WINDLASS_UPDATE_REPO_ID's value.
func setRepoID(t *testing.T, repo, id string) {
	t.Helper()
	prev, prevID := Repo, RepoID
	Repo, RepoID = repo, id
	t.Cleanup(func() { Repo, RepoID = prev, prevID })
}

// stubGitHub answers every request from routes, keyed by a URL path suffix.
// A request with no route fails the test and gets a 404.
func stubGitHub(t *testing.T, routes map[string]string) {
	t.Helper()
	prev := http.DefaultClient.Transport
	http.DefaultClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		for suffix, body := range routes {
			if strings.HasSuffix(r.URL.Path, suffix) {
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}, nil
			}
		}
		if !strings.Contains(r.URL.Path, "/attestations/") {
			t.Errorf("unexpected request %s", r.URL)
		}
		return &http.Response{StatusCode: http.StatusNotFound, Status: "404 Not Found", Body: io.NopCloser(strings.NewReader(`{}`)), Header: http.Header{}}, nil
	})
	t.Cleanup(func() { http.DefaultClient.Transport = prev })
}

func realAttestations(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(v060Attestations)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// serveAttestations answers any digest lookup with body, the way a rewritten
// release would have to: by replaying an attestation that does exist.
func serveAttestations(t *testing.T, body string) {
	t.Helper()
	prev := http.DefaultClient.Transport
	http.DefaultClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		id, err := pinnedRepoID()
		if err != nil || !strings.HasPrefix(r.URL.Path, "/repositories/"+id+"/attestations/sha256:") {
			t.Errorf("unexpected request %s", r.URL)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}, nil
	})
	t.Cleanup(func() { http.DefaultClient.Transport = prev })
}

func TestProvenanceAcceptsTheReleaseBinary(t *testing.T) {
	snapshotRoot(t)
	serveAttestations(t, realAttestations(t))
	if err := verifyV060(v060Digest, v060Tag); err != nil {
		t.Fatalf("the genuine v0.60 binary was refused: %v", err)
	}
}

func TestProvenanceIgnoresRepositoryCase(t *testing.T) {
	snapshotRoot(t)
	setRepo(t, "sulaiman-dauda/WINDLASS")
	serveAttestations(t, realAttestations(t))
	if err := verifyV060(v060Digest, v060Tag); err != nil {
		t.Fatalf("refused over the case of the repository name: %v", err)
	}
}

func TestProvenanceRefusesOtherBytes(t *testing.T) {
	snapshotRoot(t)
	serveAttestations(t, realAttestations(t))
	other := sha256.Sum256([]byte("a rewritten binary"))
	if err := verifyV060(hex.EncodeToString(other[:]), v060Tag); err == nil {
		t.Fatal("a genuine attestation was accepted for a different binary")
	}
}

func TestProvenanceRefusesAnotherTag(t *testing.T) {
	snapshotRoot(t)
	serveAttestations(t, realAttestations(t))
	for _, tag := range []string{"v0.61", "v0.6", "v0.600", "V0.60", ""} {
		if err := verifyV060(v060Digest, tag); err == nil {
			t.Errorf("the v0.60 build was accepted as release %q", tag)
		}
	}
}

func TestProvenanceRefusesAnotherRepository(t *testing.T) {
	snapshotRoot(t)
	serveAttestations(t, realAttestations(t))
	// The ID is the right one, so only the name check can refuse these.
	for _, repo := range []string{"someone-else/windlass", "Sulaiman-Dauda/windlass-fork", "Sulaiman-Dauda/windlas.", movedRepo} {
		setRepoID(t, repo, DefaultRepoID)
		err := verifyV060(v060Digest, v060Tag)
		if err == nil {
			t.Errorf("a Sulaiman-Dauda/windlass build was accepted for %s", repo)
		} else if strings.Contains(err.Error(), "WINDLASS_UPDATE_REPO_ID") {
			t.Errorf("%s: refused for the missing ID, not the name: %v", repo, err)
		}
	}
}

// The real v0.60 certificate names Sulaiman-Dauda/windlass with ID
// 1299760684. A repository of that name with any other ID is someone who
// took the name over, and must be refused.
func TestProvenanceRefusesTheRightNameWithAnotherID(t *testing.T) {
	snapshotRoot(t)
	serveAttestations(t, realAttestations(t))
	setRepoID(t, DefaultRepo, "1299760685")
	err := verifyV060(v060Digest, v060Tag)
	if err == nil || !strings.Contains(err.Error(), "repository ID") {
		t.Fatalf("verifyProvenance = %v, want a refusal by repository ID", err)
	}
}

// The default repository needs no ID set: the built-in one is the ID in the
// real v0.60 certificate.
func TestProvenanceDefaultIDMatchesTheRelease(t *testing.T) {
	snapshotRoot(t)
	serveAttestations(t, realAttestations(t))
	setRepoID(t, DefaultRepo, DefaultRepoID)
	if err := verifyV060(v060Digest, v060Tag); err != nil {
		t.Fatalf("the genuine v0.60 binary was refused with the ID given: %v", err)
	}
}

// rewriteBundle applies edit to the first bundle in the fixture.
func rewriteBundle(t *testing.T, edit func(bundle map[string]any)) string {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal([]byte(realAttestations(t)), &doc); err != nil {
		t.Fatal(err)
	}
	edit(doc["attestations"].([]any)[0].(map[string]any)["bundle"].(map[string]any))
	out, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

func TestProvenanceRefusesARewrittenStatement(t *testing.T) {
	snapshotRoot(t)
	other := sha256.Sum256([]byte("a rewritten binary"))
	otherHex := hex.EncodeToString(other[:])
	// The statement now names the attacker's binary, but the signature was
	// made over the original statement.
	body := rewriteBundle(t, func(b map[string]any) {
		env := b["dsseEnvelope"].(map[string]any)
		payload, err := base64.StdEncoding.DecodeString(env["payload"].(string))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(payload), v060Digest) {
			t.Fatal("fixture statement does not name the v0.60 digest")
		}
		env["payload"] = base64.StdEncoding.EncodeToString(
			[]byte(strings.ReplaceAll(string(payload), v060Digest, otherHex)))
	})
	serveAttestations(t, body)
	if err := verifyV060(otherHex, v060Tag); err == nil {
		t.Fatal("a statement edited after signing was accepted")
	}
}

func TestProvenanceRefusesWithoutALogEntry(t *testing.T) {
	snapshotRoot(t)
	body := rewriteBundle(t, func(b map[string]any) {
		vm := b["verificationMaterial"].(map[string]any)
		if _, ok := vm["tlogEntries"]; !ok {
			t.Fatal("fixture has no tlogEntries")
		}
		delete(vm, "tlogEntries")
	})
	serveAttestations(t, body)
	if err := verifyV060(v060Digest, v060Tag); err == nil {
		t.Fatal("an attestation with no transparency log entry was accepted")
	}
}

func TestProvenanceRefusesWhenGitHubHoldsNone(t *testing.T) {
	snapshotRoot(t)
	for name, body := range map[string]string{
		"not found": "",
		"empty":     `{"attestations":[]}`,
		"no bundle": `{"attestations":[{"bundle":null}]}`,
		"junk":      `{"attestations":[{"bundle":{"mediaType":"x"}}]}`,
		"not json":  `<html>`,
	} {
		if body == "" {
			stubGitHub(t, nil)
		} else {
			serveAttestations(t, body)
		}
		if err := verifyV060(v060Digest, v060Tag); err == nil {
			t.Errorf("%s: accepted a binary with no attestation", name)
		}
	}
}

func TestProvenanceRefusesWithoutSigstoreKeys(t *testing.T) {
	prev := trustedRoot
	trustedRoot = func(context.Context, string) (root.TrustedMaterial, error) {
		return nil, errors.New("tuf unreachable")
	}
	t.Cleanup(func() { trustedRoot = prev })
	serveAttestations(t, realAttestations(t))
	err := verifyV060(v060Digest, v060Tag)
	if err == nil || !strings.Contains(err.Error(), "tuf unreachable") {
		t.Fatalf("verifyProvenance = %v, want the key fetch failure", err)
	}
}

func TestCheckBuild(t *testing.T) {
	a := artifact{name: v060Asset, sha256: v060Digest, tag: "v0.60"}
	good := func() *verify.VerificationResult {
		return &verify.VerificationResult{
			Statement: &in_toto.Statement{
				PredicateType: provenancePredicate,
				Subject: []*in_toto.ResourceDescriptor{
					{Name: v060Asset, Digest: map[string]string{"sha256": v060Digest}},
					{Name: v060ArmAsset, Digest: map[string]string{"sha256": v060ArmDigest}},
				},
			},
			Signature: &verify.SignatureVerificationResult{Certificate: &certificate.Summary{
				SubjectAlternativeName: "https://github.com/Sulaiman-Dauda/windlass/.github/workflows/release.yaml@refs/tags/v0.60",
				Extensions: certificate.Extensions{
					SourceRepositoryURI:        "https://github.com/Sulaiman-Dauda/windlass",
					SourceRepositoryIdentifier: DefaultRepoID,
					SourceRepositoryRef:        "refs/tags/v0.60",
					RunnerEnvironment:          "github-hosted",
				},
			}},
		}
	}
	if err := checkBuild(good(), a); err != nil {
		t.Fatalf("a good build was refused: %v", err)
	}
	for name, edit := range map[string]func(*verify.VerificationResult){
		"another statement type": func(r *verify.VerificationResult) {
			r.Statement.PredicateType = "https://spdx.dev/Document/v2.3"
		},
		"another source repository": func(r *verify.VerificationResult) {
			r.Signature.Certificate.SourceRepositoryURI = "https://github.com/someone-else/windlass"
		},
		"the right name with another ID": func(r *verify.VerificationResult) {
			r.Signature.Certificate.SourceRepositoryIdentifier = "1299760685"
		},
		"no repository ID": func(r *verify.VerificationResult) {
			r.Signature.Certificate.SourceRepositoryIdentifier = ""
		},
		"the right ID with another name": func(r *verify.VerificationResult) {
			r.Signature.Certificate.SourceRepositoryURI = "https://github.com/someone-else/windlass"
			r.Signature.Certificate.SubjectAlternativeName = "https://github.com/someone-else/windlass/.github/workflows/release.yaml@refs/tags/v0.60"
		},
		"the new name with another ID": func(r *verify.VerificationResult) {
			r.Signature.Certificate.SourceRepositoryURI = "https://github.com/" + movedRepo
			r.Signature.Certificate.SubjectAlternativeName = "https://github.com/" + movedRepo + "/.github/workflows/release.yaml@refs/tags/v0.60"
			r.Signature.Certificate.SourceRepositoryIdentifier = "1299760685"
		},
		"a workflow in the other accepted repository": func(r *verify.VerificationResult) {
			r.Signature.Certificate.SubjectAlternativeName = "https://github.com/" + movedRepo + "/.github/workflows/release.yaml@refs/tags/v0.60"
		},
		"a branch": func(r *verify.VerificationResult) {
			r.Signature.Certificate.SourceRepositoryRef = "refs/heads/main"
		},
		"a self-hosted runner": func(r *verify.VerificationResult) {
			r.Signature.Certificate.RunnerEnvironment = "self-hosted"
		},
		"the digest under another name": func(r *verify.VerificationResult) {
			r.Statement.Subject[0].Name = "install.sh"
		},
		"no subjects":    func(r *verify.VerificationResult) { r.Statement.Subject = nil },
		"no statement":   func(r *verify.VerificationResult) { r.Statement = nil },
		"no certificate": func(r *verify.VerificationResult) { r.Signature.Certificate = nil },
	} {
		r := good()
		edit(r)
		if err := checkBuild(r, a); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if err := checkBuild(nil, a); err == nil {
		t.Error("nil result accepted")
	}

	// After the planned move the certificate names the new organisation and
	// keeps the ID, and that passes.
	moved := good()
	moved.Signature.Certificate.SourceRepositoryURI = "https://github.com/" + movedRepo
	moved.Signature.Certificate.SubjectAlternativeName = "https://github.com/" + movedRepo + "/.github/workflows/release.yaml@refs/tags/v0.60"
	if err := checkBuild(moved, a); err != nil {
		t.Errorf("the right ID under %s was refused: %v", movedRepo, err)
	}

	// A fork with its ID given is held to that ID, not the built-in one.
	setRepoID(t, "someone-else/windlass", "42")
	fork := good()
	fork.Signature.Certificate.SourceRepositoryURI = "https://github.com/someone-else/windlass"
	fork.Signature.Certificate.SubjectAlternativeName = "https://github.com/someone-else/windlass/.github/workflows/release.yaml@refs/tags/v0.60"
	if err := checkBuild(fork, a); err == nil {
		t.Error("a fork build carrying the default ID was accepted for a fork pinned to 42")
	}
	fork.Signature.Certificate.SourceRepositoryIdentifier = "42"
	if err := checkBuild(fork, a); err != nil {
		t.Errorf("the fork's own build was refused: %v", err)
	}
}

func TestPinnedRepoID(t *testing.T) {
	for _, c := range []struct {
		repo, id string
		want     string
		refuse   string
	}{
		{DefaultRepo, "", DefaultRepoID, ""},
		{"sulaiman-dauda/WINDLASS", "", DefaultRepoID, ""},
		{DefaultRepo, "42", "42", ""},
		{"someone-else/windlass", "42", "42", ""},
		{"someone-else/windlass", "", "", "WINDLASS_UPDATE_REPO_ID must be set"},
		{movedRepo, "", "", "WINDLASS_UPDATE_REPO_ID must be set"},
		{DefaultRepo, "12ab", "", "not a numeric"},
		{DefaultRepo, "-1", "", "not a numeric"},
		{DefaultRepo, "+42", "", "not a numeric"},
		{DefaultRepo, "0", "", "not a numeric"},
		{DefaultRepo, "01299760684", DefaultRepoID, ""},
		{DefaultRepo, " 42\n", "42", ""},
	} {
		setRepoID(t, c.repo, c.id)
		got, err := pinnedRepoID()
		if c.refuse != "" {
			if err == nil || !strings.Contains(err.Error(), c.refuse) {
				t.Errorf("%s with ID %q: %q, %v; want a refusal with %q", c.repo, c.id, got, err, c.refuse)
			}
			continue
		}
		if err != nil || got != c.want {
			t.Errorf("%s with ID %q: %q, %v; want %q", c.repo, c.id, got, err, c.want)
		}
	}
}

// A changed WINDLASS_UPDATE_REPO without its ID refuses the check itself,
// before any request, and says what to set.
func TestCheckRefusesAChangedRepoWithoutItsID(t *testing.T) {
	stubGitHub(t, nil) // any request fails the test
	setRepoID(t, "someone-else/windlass", "")
	svc := New(slog.New(slog.DiscardHandler), t.TempDir(), func() {})
	_, err := svc.Check(context.Background())
	if err == nil || !strings.Contains(err.Error(), "WINDLASS_UPDATE_REPO_ID") {
		t.Fatalf("Check = %v, want a refusal naming WINDLASS_UPDATE_REPO_ID", err)
	}
	snapshotRoot(t)
	serveAttestations(t, realAttestations(t))
	if err := verifyV060(v060Digest, v060Tag); err == nil || !strings.Contains(err.Error(), "WINDLASS_UPDATE_REPO_ID") {
		t.Fatalf("verifyProvenance = %v, want a refusal naming WINDLASS_UPDATE_REPO_ID", err)
	}
}

// The one statement of a release names both binaries, and the signature
// check accepts either digest. Only checkBuild ties a digest to its name, so
// this also fails if verifyProvenance stops calling it.
func TestProvenanceRefusesTheOtherArchitecture(t *testing.T) {
	snapshotRoot(t)
	serveAttestations(t, realAttestations(t))
	ctx := context.Background()
	arm := artifact{name: v060ArmAsset, sha256: v060ArmDigest, tag: v060Tag}
	if err := verifyProvenance(ctx, arm, ""); err != nil {
		t.Fatalf("the genuine arm64 binary was refused: %v", err)
	}
	swapped := artifact{name: v060Asset, sha256: v060ArmDigest, tag: v060Tag}
	err := verifyProvenance(ctx, swapped, "")
	if err == nil || !strings.Contains(err.Error(), "does not name these bytes") {
		t.Fatalf("the arm64 binary as the amd64 asset: %v, want a refusal by name", err)
	}
}

// Without a certificate transparency log to check against, the proof inside
// the signing certificate cannot be verified, and that must refuse.
func TestProvenanceRefusesWithoutCertificateTransparency(t *testing.T) {
	b, err := os.ReadFile("testdata/trusted_root.json")
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	if logs, _ := doc["ctlogs"].([]any); len(logs) == 0 {
		t.Fatal("fixture trusted root has no ctlogs")
	}
	delete(doc, "ctlogs")
	stripped, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	prev := trustedRoot
	trustedRoot = func(context.Context, string) (root.TrustedMaterial, error) {
		return root.NewTrustedRootFromJSON(stripped)
	}
	t.Cleanup(func() { trustedRoot = prev })
	serveAttestations(t, realAttestations(t))
	if err := verifyV060(v060Digest, v060Tag); err == nil {
		t.Fatal("accepted with no certificate transparency log to verify against")
	}
}

// A release rewritten by someone who can edit it: the binary and
// checksums.txt agree with each other, so the checksum passes.
func rewrittenRelease(t *testing.T) (Release, map[string]string) {
	t.Helper()
	binary := "#!/bin/sh\necho not windlass\n"
	sum := sha256.Sum256([]byte(binary))
	return Release{
		Version:     v060Tag,
		assetURL:    "https://example.invalid/bin",
		checksumURL: "https://example.invalid/sums",
	}, map[string]string{
		"/bin":  binary,
		"/sums": hex.EncodeToString(sum[:]) + "  windlass-linux-" + runtime.GOARCH + "\n",
	}
}

func TestFetchVerifiedRefusesARewrittenRelease(t *testing.T) {
	snapshotRoot(t)
	for _, c := range []struct {
		name         string
		attestations string
		want         string
	}{
		{"no attestation", "", "GitHub holds no attestation"},
		{"replayed attestation", realAttestations(t), "does not match any digest"},
	} {
		rel, routes := rewrittenRelease(t)
		if c.attestations != "" {
			routes["/attestations/sha256:"+sha256Hex(routes["/bin"])] = c.attestations
		}
		stubGitHub(t, routes)
		dir := t.TempDir()
		svc := New(slog.New(slog.DiscardHandler), t.TempDir(), func() { t.Error("restart called") })
		path, err := svc.fetchVerified(context.Background(), rel, dir)
		if err == nil || !strings.Contains(err.Error(), "build provenance") || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: fetchVerified = %q, %v; want a build provenance refusal with %q", c.name, path, err, c.want)
		}
		left, _ := filepath.Glob(filepath.Join(dir, "*"))
		if len(left) != 0 {
			t.Errorf("%s: refused binary left on disk: %v", c.name, left)
		}
	}
}

func TestFetchVerifiedStillChecksTheChecksum(t *testing.T) {
	snapshotRoot(t)
	rel, routes := rewrittenRelease(t)
	routes["/bin"] = "truncated"
	stubGitHub(t, routes)
	dir := t.TempDir()
	svc := New(slog.New(slog.DiscardHandler), t.TempDir(), func() { t.Error("restart called") })
	_, err := svc.fetchVerified(context.Background(), rel, dir)
	if err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("fetchVerified = %v, want a checksum mismatch", err)
	}
	left, _ := filepath.Glob(filepath.Join(dir, "*"))
	if len(left) != 0 {
		t.Errorf("mismatched binary left on disk: %v", left)
	}
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// A second Apply would download over the file the first has verified.
func TestApplyRunsOneAtATime(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("self-update is Linux only")
	}
	t.Setenv("WINDLASS_NO_SELF_UPDATE", "")
	// The release lookup fails, so an Apply that gets past the lock stops there.
	stubGitHub(t, map[string]string{"/releases/latest": "not JSON"})
	svc := New(slog.New(slog.DiscardHandler), t.TempDir(), func() { t.Error("restart called") })
	svc.applying.Lock()
	err := svc.Apply(context.Background())
	if err == nil || !strings.Contains(err.Error(), "already being installed") {
		t.Fatalf("Apply during another Apply = %v, want a refusal", err)
	}
	svc.applying.Unlock()
	// A failed Apply gives the lock back.
	if err := svc.Apply(context.Background()); err == nil || strings.Contains(err.Error(), "already being installed") {
		t.Fatalf("Apply after the first finished = %v, want its own failure", err)
	}
	if !svc.applying.TryLock() {
		t.Fatal("a failed Apply kept the lock")
	}
}

// An older release marked latest carries genuine provenance, so Check is the
// only place that keeps it from being installed.
func TestCheckDoesNotOfferAnOlderRelease(t *testing.T) {
	prev := version.Version
	version.Version = "v0.61"
	t.Cleanup(func() { version.Version = prev })
	for tag, want := range map[string]bool{"v0.60": false, "v0.61": false, "v0.62": true} {
		stubGitHub(t, map[string]string{"/releases/latest": `{"tag_name":"` + tag + `","assets":[` +
			`{"name":"windlass-linux-` + runtime.GOARCH + `","browser_download_url":"https://example.invalid/bin"}]}`})
		svc := New(slog.New(slog.DiscardHandler), t.TempDir(), func() {})
		rel, err := svc.Check(context.Background())
		if err != nil {
			t.Fatalf("%s: %v", tag, err)
		}
		if rel.UpdateReady != want {
			t.Errorf("running v0.61, latest %s: UpdateReady = %v, want %v", tag, rel.UpdateReady, want)
		}
	}
}
