package backups

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// stallTestClient points a client at server with a short stall limit.
func stallTestClient(server *httptest.Server, stall time.Duration) *s3Client {
	client := newS3(S3Config{
		Endpoint: server.URL, Region: "test", Bucket: "backups",
		AccessKey: "access", SecretKey: "secret",
	})
	client.stall = stall
	return client
}

// A download that keeps moving data for several times the stall limit must
// succeed: the limit is for a stall, not for the whole transfer.
func TestGetFileSucceedsWhileDataKeepsMoving(t *testing.T) {
	const chunks = 15
	chunk := []byte("0123456789abcdef")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		for i := range chunks {
			if i > 0 {
				time.Sleep(40 * time.Millisecond)
			}
			_, _ = w.Write(chunk)
			w.(http.Flusher).Flush()
		}
	}))
	defer server.Close()

	client := stallTestClient(server, 200*time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	path := filepath.Join(t.TempDir(), "archive.tar.gz")
	if err := client.GetFile(ctx, "archive.tar.gz", path); err != nil {
		t.Fatalf("GetFile: %v", err)
	}
	got, err := os.ReadFile(path) //nolint:gosec // G304: a file under t.TempDir()
	if err != nil {
		t.Fatal(err)
	}
	if want := bytes.Repeat(chunk, chunks); !bytes.Equal(got, want) {
		t.Fatalf("downloaded %d bytes, want %d", len(got), len(want))
	}
}

// A slow answer to the request is not a stall: the wait for response headers
// is not stall-limited, so a server that takes longer than the limit to answer
// still succeeds.
func TestGetFileWaitsForSlowHeaders(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(600 * time.Millisecond)
		_, _ = w.Write([]byte("archive"))
	}))
	defer server.Close()

	client := stallTestClient(server, 200*time.Millisecond)
	path := filepath.Join(t.TempDir(), "archive.tar.gz")
	if err := client.GetFile(context.Background(), "archive.tar.gz", path); err != nil {
		t.Fatalf("GetFile: %v", err)
	}
}

// A download that stops sending fails about one stall limit after the data
// stops, names the stall, and leaves no partial file behind.
func TestGetFileFailsWhenDataStopsAndRemovesPartialFile(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("partial"))
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-time.After(10 * time.Second):
		}
	}))
	defer server.Close()

	client := stallTestClient(server, 200*time.Millisecond)
	path := filepath.Join(t.TempDir(), "archive.tar.gz")
	start := time.Now()
	err := client.GetFile(context.Background(), "archive.tar.gz", path)
	elapsed := time.Since(start)
	if err == nil || !strings.Contains(err.Error(), "no data moved") {
		t.Fatalf("GetFile error = %v, want a stall", err)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("GetFile took %s to fail, want about the stall limit", elapsed)
	}
	if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
		t.Fatalf("partial file still exists: %v", statErr)
	}
}

// An upload that keeps moving for several times the stall limit succeeds.
func TestPutFileSucceedsWhileUploadKeepsMoving(t *testing.T) {
	const chunk = 64 << 10
	const chunks = 16
	var received int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		buf := make([]byte, chunk)
		for {
			n, err := r.Body.Read(buf)
			received += n
			if err != nil {
				break
			}
			time.Sleep(40 * time.Millisecond)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	path := filepath.Join(t.TempDir(), "archive.tar.gz")
	if err := os.WriteFile(path, make([]byte, chunk*chunks), 0o600); err != nil {
		t.Fatal(err)
	}
	client := stallTestClient(server, 200*time.Millisecond)
	if err := client.PutFile(context.Background(), "archive.tar.gz", path); err != nil {
		t.Fatalf("PutFile: %v", err)
	}
	if received != chunk*chunks {
		t.Fatalf("server received %d bytes, want %d", received, chunk*chunks)
	}
}

// An upload whose body stops being read fails about one stall limit later and
// names the stall.
func TestPutFileFailsWhenUploadStalls(t *testing.T) {
	// The server does not cancel the request context while its body is unread,
	// so the handler waits on this channel, closed when the test is done.
	done := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		buf := make([]byte, 1024)
		_, _ = r.Body.Read(buf)
		select {
		case <-done:
		case <-time.After(10 * time.Second):
		}
	}))
	defer server.Close()
	defer close(done)

	// Large enough that the socket buffers fill and the sender blocks.
	path := filepath.Join(t.TempDir(), "archive.tar.gz")
	if err := os.WriteFile(path, make([]byte, 64<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	client := stallTestClient(server, 200*time.Millisecond)
	start := time.Now()
	err := client.PutFile(context.Background(), "archive.tar.gz", path)
	elapsed := time.Since(start)
	if err == nil || !strings.Contains(err.Error(), "no data moved") {
		t.Fatalf("PutFile error = %v, want a stall", err)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("PutFile took %s to fail, want about the stall limit", elapsed)
	}
}

// A download whose headers arrive and then no body bytes fails about one stall
// limit after the headers, instead of waiting for the caller's context.
func TestGetFileFailsWhenHeadersArriveThenNoBody(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "1000")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-time.After(10 * time.Second):
		}
	}))
	defer server.Close()

	client := stallTestClient(server, 200*time.Millisecond)
	path := filepath.Join(t.TempDir(), "archive.tar.gz")
	start := time.Now()
	err := client.GetFile(context.Background(), "archive.tar.gz", path)
	elapsed := time.Since(start)
	if err == nil || !strings.Contains(err.Error(), "no data moved") {
		t.Fatalf("GetFile error = %v, want a stall", err)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("GetFile took %s to fail, want about the stall limit", elapsed)
	}
	if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
		t.Fatalf("partial file still exists: %v", statErr)
	}
}

// An upload whose response headers arrive and then no response body bytes
// does not hang the call: the drain of the response is stall-limited.
func TestPutFileReturnsWhenResponseBodyStops(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("ETag", `"etag"`)
		w.Header().Set("Content-Length", "1000")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-time.After(10 * time.Second):
		}
	}))
	defer server.Close()

	path := filepath.Join(t.TempDir(), "archive.tar.gz")
	if err := os.WriteFile(path, []byte("archive"), 0o600); err != nil {
		t.Fatal(err)
	}
	client := stallTestClient(server, 200*time.Millisecond)
	start := time.Now()
	err := client.PutFile(context.Background(), "archive.tar.gz", path)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("PutFile: %v", err)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("PutFile took %s, want about the stall limit", elapsed)
	}
}

// The transport can reach the end of the request body after the response
// headers have arrived. That must not stop the limit on the response, or a
// server that then goes quiet holds the upload until its caller gives up.
func TestLateEndOfUploadKeepsResponseLimit(t *testing.T) {
	client := &s3Client{stall: 50 * time.Millisecond}
	w := client.watch(context.Background())
	defer w.stop()
	w.answer()
	if _, err := (stallBody{stallReader{strings.NewReader(""), w}}).Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("Read = %v, want EOF", err)
	}
	select {
	case <-w.ctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the end of the upload switched the stall limit off")
	}
	if !errors.Is(context.Cause(w.ctx), errStalled) {
		t.Fatalf("cause = %v, want a stall", context.Cause(w.ctx))
	}
}

// Over HTTP/2 the end of an upload is read before the last of it is sent, so
// the stall limit would pause too early. The client never speaks it.
func TestS3SpeaksHTTP1(t *testing.T) {
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 1 {
			t.Errorf("request used %s, want HTTP/1.1", r.Proto)
		}
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("ETag", `"etag"`)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()

	client := newS3(S3Config{Endpoint: server.URL, Bucket: "backups"})
	roots := server.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
	client.http.Transport.(*http.Transport).TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	path := filepath.Join(t.TempDir(), "archive.tar.gz")
	if err := os.WriteFile(path, []byte("archive"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := client.PutFile(context.Background(), "archive.tar.gz", path); err != nil {
		t.Fatalf("PutFile: %v", err)
	}
}

// Finishing a large upload posts a list of its parts, which can be too big for
// the connection's buffers, so the limit covers that body too, redirected or not.
func TestPostFailsWhenItsBodyStalls(t *testing.T) {
	release := make(chan struct{})
	stuck := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
	}))
	defer stuck.Close()
	defer close(release)
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		http.Redirect(w, r, stuck.URL, http.StatusTemporaryRedirect)
	}))
	defer redirect.Close()

	for name, server := range map[string]*httptest.Server{"direct": stuck, "redirected": redirect} {
		client := stallTestClient(server, 200*time.Millisecond)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		err := client.post(ctx, client.objectURL("key"), make([]byte, 32<<20), "finish", nil)
		cancel()
		if err == nil || !strings.Contains(err.Error(), "no data moved") {
			t.Errorf("%s: post = %v, want the stall limit to end it", name, err)
		}
	}
}

// Starting a multipart upload posts nothing, and S3 can refuse a chunked body.
func TestEmptyPostIsNotChunked(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength != 0 || len(r.TransferEncoding) != 0 {
			t.Errorf("Content-Length %d, Transfer-Encoding %v, want 0 and none", r.ContentLength, r.TransferEncoding)
		}
	}))
	defer server.Close()
	client := stallTestClient(server, time.Second)
	if err := client.post(context.Background(), client.objectURL("key")+"?uploads=", nil, "start", nil); err != nil {
		t.Fatal(err)
	}
}
