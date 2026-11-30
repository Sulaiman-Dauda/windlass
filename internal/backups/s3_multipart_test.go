package backups

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// fakeMultipart answers S3's multipart calls, keeping each part, and fails
// the part numbered failPart when it is set.
type fakeMultipart struct {
	mu       sync.Mutex
	failPart string
	calls    []string
	parts    map[string][]byte
	complete string
	aborted  bool
}

func (f *fakeMultipart) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	q := r.URL.Query()
	f.calls = append(f.calls, r.Method+" "+r.URL.RawQuery)
	if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 ") {
		http.Error(w, "unsigned", http.StatusForbidden)
		return
	}
	switch {
	case r.Method == http.MethodPost && q.Has("uploads"):
		fmt.Fprint(w, `<InitiateMultipartUploadResult><UploadId>up/1+x</UploadId></InitiateMultipartUploadResult>`)
	case r.Method == http.MethodPut && q.Get("uploadId") == "up/1+x":
		n := q.Get("partNumber")
		if n == f.failPart {
			http.Error(w, "slow down", http.StatusServiceUnavailable)
			return
		}
		body, _ := io.ReadAll(r.Body)
		f.parts[n] = body
		w.Header().Set("ETag", `"etag-`+n+`"`)
	case r.Method == http.MethodPost && q.Get("uploadId") == "up/1+x":
		body, _ := io.ReadAll(r.Body)
		f.complete = string(body)
		fmt.Fprint(w, `<CompleteMultipartUploadResult></CompleteMultipartUploadResult>`)
	case r.Method == http.MethodDelete && q.Get("uploadId") == "up/1+x":
		f.aborted = true
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "unexpected "+r.Method+" "+r.URL.String(), http.StatusBadRequest)
	}
}

func multipartFile(t *testing.T, size int) (string, []byte) {
	t.Helper()
	data := bytes.Repeat([]byte("0123456789"), size/10+1)[:size]
	p := filepath.Join(t.TempDir(), "a.tar.gz")
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return p, data
}

func lowMultipart(t *testing.T) {
	above, part := multipartAbove, partSize
	multipartAbove, partSize = 100, 40
	t.Cleanup(func() { multipartAbove, partSize = above, part })
}

func TestPutFileUploadsLargeFilesInParts(t *testing.T) {
	lowMultipart(t)
	f := &fakeMultipart{parts: map[string][]byte{}}
	server := httptest.NewServer(f)
	defer server.Close()
	client := newS3(S3Config{Endpoint: server.URL, Region: "test", Bucket: "b", AccessKey: "a", SecretKey: "s"})
	p, data := multipartFile(t, 105)
	if err := client.PutFile(context.Background(), "shop/a.tar.gz", p); err != nil {
		t.Fatal(err)
	}
	got := append(append(f.parts["1"], f.parts["2"]...), f.parts["3"]...)
	if len(f.parts) != 3 || !bytes.Equal(got, data) {
		t.Fatalf("parts = %d holding %d bytes, want 3 holding %d", len(f.parts), len(got), len(data))
	}
	for _, n := range []string{"1", "2", "3"} {
		if !strings.Contains(f.complete, "<PartNumber>"+n+"</PartNumber><ETag>&#34;etag-"+n+"&#34;</ETag>") {
			t.Fatalf("complete body = %s", f.complete)
		}
	}
	if f.calls[0] != "POST uploads=" || f.aborted {
		t.Fatalf("calls = %v, aborted %v", f.calls, f.aborted)
	}
	// The upload id is sent encoded, as it is signed.
	if !strings.Contains(f.calls[1], "uploadId=up%2F1%2Bx") || !strings.HasPrefix(f.calls[1], "PUT partNumber=1&") {
		t.Fatalf("part query = %q", f.calls[1])
	}
}

func TestPutFileAbortsAFailedMultipartUpload(t *testing.T) {
	lowMultipart(t)
	f := &fakeMultipart{parts: map[string][]byte{}, failPart: "2"}
	server := httptest.NewServer(f)
	defer server.Close()
	client := newS3(S3Config{Endpoint: server.URL, Region: "test", Bucket: "b", AccessKey: "a", SecretKey: "s"})
	p, _ := multipartFile(t, 105)
	err := client.PutFile(context.Background(), "shop/a.tar.gz", p)
	if err == nil || !strings.Contains(err.Error(), "s3 put part 2") {
		t.Fatalf("PutFile = %v", err)
	}
	if !f.aborted || f.complete != "" {
		t.Fatalf("aborted %v, complete %q", f.aborted, f.complete)
	}
}

// A small file still goes up in one PUT.
func TestPutFileSmallIsOnePut(t *testing.T) {
	lowMultipart(t)
	var calls []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.RawQuery)
	}))
	defer server.Close()
	client := newS3(S3Config{Endpoint: server.URL, Region: "test", Bucket: "b", AccessKey: "a", SecretKey: "s"})
	p, _ := multipartFile(t, 100)
	if err := client.PutFile(context.Background(), "shop/a.tar.gz", p); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 1 || calls[0] != "PUT " {
		t.Fatalf("calls = %v", calls)
	}
}

// S3 can answer the finishing POST with 200 and an error in the body.
func TestPostFailsOnAnErrorBody(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<?xml version="1.0"?><Error><Code>InternalError</Code><Message>try again</Message></Error>`)
	}))
	defer server.Close()
	client := newS3(S3Config{Endpoint: server.URL, Region: "test", Bucket: "b", AccessKey: "a", SecretKey: "s"})
	err := client.post(context.Background(), client.objectURL("k")+"?uploadId=1", nil, "s3 finish upload", nil)
	if err == nil || !strings.Contains(err.Error(), "InternalError") {
		t.Fatalf("post = %v", err)
	}
}
