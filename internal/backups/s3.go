package backups

// Minimal S3-compatible client: PUT, multipart upload, GET and DELETE with
// AWS Signature V4. A full SDK is not justified for so few calls (principle
// 10). Works with AWS S3, Cloudflare R2, Backblaze B2, and MinIO.

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

type S3Config struct {
	// Endpoint like "https://s3.eu-central-1.amazonaws.com" or an R2/MinIO URL.
	Endpoint  string `json:"endpoint"`
	Region    string `json:"region"`
	Bucket    string `json:"bucket"`
	AccessKey string `json:"access_key"`
	SecretKey string `json:"secret_key"`
	// KeyPrefix namespaces objects, e.g. "windlass/".
	KeyPrefix string `json:"key_prefix,omitempty"`
}

func (c S3Config) Configured() bool {
	return c.Endpoint != "" && c.Bucket != "" && c.AccessKey != "" && c.SecretKey != ""
}

// s3StallLimit is how long a request body may go without moving a byte before
// the request is cancelled. It is not a limit on the whole transfer: a slow but
// steady download or upload of any size is not cut off.
const s3StallLimit = 5 * time.Minute

// s3HeaderWait bounds the wait for response headers. It is the bound the old
// total timeout gave these requests: S3 can take minutes to answer a finishing
// multipart upload before it sends anything, so it is not stall-limited.
const s3HeaderWait = 30 * time.Minute

type s3Client struct {
	cfg  S3Config
	http *http.Client
	// stall is s3StallLimit; a field so tests can use milliseconds.
	stall time.Duration
}

func newS3(cfg S3Config) *s3Client {
	if cfg.Region == "" {
		cfg.Region = "auto"
	}
	// A clone keeps the environment's proxy settings and the default dial and
	// idle settings. The total request time is not capped, so the bound on
	// waiting for response headers is what stops a server that never answers.
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.ResponseHeaderTimeout = s3HeaderWait
	// HTTP/1.1 only. Go's HTTP/2 client reads the end of an upload before it
	// sends the last of it, which would pause the stall limit too early.
	tr.Protocols = new(http.Protocols)
	tr.Protocols.SetHTTP1(true)
	return &s3Client{cfg: cfg, http: &http.Client{Transport: tr}, stall: s3StallLimit}
}

// errStalled is the cancellation cause when a request stops moving data.
var errStalled = errors.New("no data moved")

// stallWatch cancels its context when no bytes have moved for the limit. It
// covers one request, its body and its response. The limit runs only while
// bytes are due to move: it starts when the response headers arrive or the
// first body byte moves, and pauses when the request body ends, so the wait
// for response headers is not stall-limited.
type stallWatch struct {
	ctx    context.Context
	cancel context.CancelCauseFunc
	limit  time.Duration

	mu    sync.Mutex // guards timer and answered
	timer *time.Timer
	// answered is set once the response headers arrive. The transport reads
	// the request body from its own goroutine and can reach the end of it
	// after that, which must not pause the limit on the response.
	answered bool
}

func (c *s3Client) watch(parent context.Context) *stallWatch {
	ctx, cancel := context.WithCancelCause(parent)
	w := &stallWatch{ctx: ctx, cancel: cancel, limit: c.stall}
	w.timer = time.AfterFunc(c.stall, func() { cancel(errStalled) })
	w.timer.Stop() // idle until the first byte moves or the headers arrive
	return w
}

// touch records progress, restarting the limit.
func (w *stallWatch) touch() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.timer.Reset(w.limit)
}

// answer starts the limit on the response: its headers have arrived.
func (w *stallWatch) answer() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.answered = true
	w.timer.Reset(w.limit)
}

// sent pauses the limit when the request body ends, while the server prepares
// its response headers. It does nothing once they have arrived.
func (w *stallWatch) sent() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.answered {
		w.timer.Stop()
	}
}

// stop ends the watch and releases its context.
func (w *stallWatch) stop() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.timer.Stop()
	w.cancel(nil)
}

// err names a stall when one caused err, so the failure says why it stopped.
func (w *stallWatch) err(err error, what string) error {
	if errors.Is(context.Cause(w.ctx), errStalled) {
		return fmt.Errorf("%s: no data moved for %s: %w", what, w.limit, err)
	}
	return err
}

// stallReader reports each read that moves bytes to its watch.
type stallReader struct {
	r io.Reader
	w *stallWatch
}

func (s stallReader) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	if n > 0 {
		s.w.touch()
	}
	return n, err
}

// stallBody is a stallReader for a request body, whose end pauses the watch
// until the response headers arrive.
type stallBody struct{ stallReader }

func (s stallBody) Read(p []byte) (int, error) {
	n, err := s.stallReader.Read(p)
	if err != nil {
		s.w.sent()
	}
	return n, err
}

func (c *s3Client) objectURL(key string) string {
	return strings.TrimSuffix(c.cfg.Endpoint, "/") + "/" + c.cfg.Bucket + "/" + escapeS3Key(c.cfg.KeyPrefix+key)
}

// escapeS3Key percent-encodes an S3 object key for use in a request URL while
// keeping "/" as a literal path separator. SigV4 canonicalisation requires every
// byte outside A-Za-z0-9-_.~ to be percent-encoded; url.PathEscape leaves
// sub-delims such as "&", "=", and "+" alone, which produces SignatureDoesNotMatch
// against S3-compatible backends when those characters appear in a key (or key_prefix).
func escapeS3Key(key string) string {
	var b strings.Builder
	b.Grow(len(key) + 8)
	for i := 0; i < len(key); i++ {
		c := key[i]
		switch {
		case c == '/':
			b.WriteByte(c)
		case (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == '~':
			b.WriteByte(c)
		default:
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

// S3 refuses a single PUT over 5 GiB, so a larger file goes up in parts.
// Variables so tests can use small files.
var (
	multipartAbove int64 = 5 << 30
	partSize       int64 = 64 << 20
)

// maxParts is the most parts S3 takes in one upload.
const maxParts = 10000

// PutFile uploads a local file.
func (c *s3Client) PutFile(ctx context.Context, key, path string) error {
	f, err := os.Open(path) // #nosec G304 -- path is an archive in the backups dir
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	if st.Size() > multipartAbove {
		return c.putMultipart(ctx, key, f, st.Size())
	}
	_, err = c.putPart(ctx, http.MethodPut, c.objectURL(key), io.NewSectionReader(f, 0, st.Size()), "s3 put")
	return err
}

// putPart sends the section r as the body of one signed request and returns
// the response's ETag. SigV4 needs the payload hash, so the section is read
// twice (hash, then send) rather than buffered in memory.
func (c *s3Client) putPart(ctx context.Context, method, url string, r *io.SectionReader, what string) (string, error) {
	h := sha256.New()
	if _, err := io.Copy(h, r); err != nil {
		return "", err
	}
	payloadHash := hex.EncodeToString(h.Sum(nil))
	if _, err := r.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	w := c.watch(ctx)
	defer w.stop()
	req, err := http.NewRequestWithContext(w.ctx, method, url, stallBody{stallReader{r, w}})
	if err != nil {
		return "", err
	}
	req.ContentLength = r.Size()
	c.sign(req, payloadHash)
	resp, err := c.http.Do(req)
	if err != nil {
		return "", w.err(err, what)
	}
	w.answer()
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(stallReader{resp.Body, w}, 2048))
		return "", fmt.Errorf("%s: %s: %s", what, resp.Status, body)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(stallReader{resp.Body, w}, 1<<20))
	return resp.Header.Get("ETag"), nil
}

// putMultipart uploads f in parts. A failure part way aborts the upload, so
// the bucket does not keep paying for parts nothing will finish.
func (c *s3Client) putMultipart(ctx context.Context, key string, f *os.File, size int64) error {
	part := max(partSize, (size+maxParts-1)/maxParts)
	var started struct {
		UploadID string `xml:"UploadId"`
	}
	if err := c.post(ctx, c.objectURL(key)+"?"+s3Query("uploads", ""), nil, "s3 start upload", &started); err != nil {
		return err
	}
	if started.UploadID == "" {
		return errors.New("s3 start upload: no upload id in the answer")
	}
	upload := s3Query("uploadId", started.UploadID)
	abort := func(cause error) error {
		actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		if err := c.del(actx, c.objectURL(key)+"?"+upload, "s3 abort upload"); err != nil {
			return fmt.Errorf("%w; the unfinished upload %s may hold parts in the bucket: %w", cause, started.UploadID, err)
		}
		return cause
	}

	type completedPart struct {
		Number int    `xml:"PartNumber"`
		ETag   string `xml:"ETag"`
	}
	var parts []completedPart
	for n, off := 1, int64(0); off < size; n, off = n+1, off+part {
		url := c.objectURL(key) + "?" + s3Query("partNumber", strconv.Itoa(n), "uploadId", started.UploadID)
		etag, err := c.putPart(ctx, http.MethodPut, url, io.NewSectionReader(f, off, min(part, size-off)), fmt.Sprintf("s3 put part %d", n))
		if err != nil {
			return abort(err)
		}
		if etag == "" {
			return abort(fmt.Errorf("s3 put part %d: no ETag in the answer", n))
		}
		parts = append(parts, completedPart{Number: n, ETag: etag})
	}
	body, err := xml.Marshal(struct {
		XMLName xml.Name        `xml:"CompleteMultipartUpload"`
		Parts   []completedPart `xml:"Part"`
	}{Parts: parts})
	if err != nil {
		return abort(err)
	}
	if err := c.post(ctx, c.objectURL(key)+"?"+upload, body, "s3 finish upload", nil); err != nil {
		return abort(err)
	}
	return nil
}

// post sends a signed POST with body and decodes the XML answer into out,
// when given. S3 can answer a finishing upload with 200 and an error in the
// body, so an Error element fails the call whatever the status.
func (c *s3Client) post(ctx context.Context, url string, body []byte, what string, out any) error {
	w := c.watch(ctx)
	defer w.stop()
	req, err := http.NewRequestWithContext(w.ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	// An empty body stays as NewRequest set it: wrapped, it would go out
	// chunked, which S3 can refuse. A redirect sends the body again.
	if len(body) > 0 {
		req.GetBody = func() (io.ReadCloser, error) {
			return io.NopCloser(stallBody{stallReader{bytes.NewReader(body), w}}), nil
		}
		req.Body, _ = req.GetBody()
	}
	req.ContentLength = int64(len(body))
	c.sign(req, hashHex(body))
	resp, err := c.http.Do(req)
	if err != nil {
		return w.err(err, what)
	}
	w.answer()
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(stallReader{resp.Body, w}, 1<<20))
	if err != nil {
		return w.err(fmt.Errorf("%s: %w", what, err), what)
	}
	if resp.StatusCode >= 300 {
		return fmt.Errorf("%s: %s: %s", what, resp.Status, clip(string(data), 2048))
	}
	var failed struct {
		XMLName xml.Name
		Code    string `xml:"Code"`
		Message string `xml:"Message"`
	}
	if xml.Unmarshal(data, &failed) == nil && failed.XMLName.Local == "Error" {
		return fmt.Errorf("%s: %s: %s", what, failed.Code, failed.Message)
	}
	if out != nil {
		if err := xml.Unmarshal(data, out); err != nil {
			return fmt.Errorf("%s: read the answer: %w", what, err)
		}
	}
	return nil
}

// del sends a signed DELETE.
func (c *s3Client) del(ctx context.Context, url, what string) error {
	w := c.watch(ctx)
	defer w.stop()
	req, err := http.NewRequestWithContext(w.ctx, http.MethodDelete, url, nil)
	if err != nil {
		return err
	}
	c.sign(req, emptyPayloadHash)
	resp, err := c.http.Do(req)
	if err != nil {
		return w.err(err, what)
	}
	w.answer()
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(stallReader{resp.Body, w}, 2048))
		return fmt.Errorf("%s: %s: %s", what, resp.Status, body)
	}
	return nil
}

// s3Query is a query string in SigV4's canonical form, given as name and
// value pairs: each encoded, sorted by name. The request sends it as it is
// signed.
func s3Query(pairs ...string) string {
	var parts []string
	for i := 0; i+1 < len(pairs); i += 2 {
		parts = append(parts, s3Encode(pairs[i])+"="+s3Encode(pairs[i+1]))
	}
	slices.Sort(parts)
	return strings.Join(parts, "&")
}

// s3Encode percent-encodes every byte outside A-Za-z0-9-_.~, as SigV4
// wants for query names and values.
func s3Encode(v string) string {
	return strings.ReplaceAll(escapeS3Key(v), "/", "%2F")
}

// GetFile downloads an object to a local file.
// A failed or cancelled download removes its partial file, so an unfinished
// archive is never left on disk.
func (c *s3Client) GetFile(ctx context.Context, key, path string) error {
	w := c.watch(ctx)
	defer w.stop()
	req, err := http.NewRequestWithContext(w.ctx, http.MethodGet, c.objectURL(key), nil)
	if err != nil {
		return err
	}
	c.sign(req, emptyPayloadHash)

	resp, err := c.http.Do(req)
	if err != nil {
		return w.err(err, "s3 get")
	}
	w.answer()
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(stallReader{resp.Body, w}, 2048))
		return fmt.Errorf("s3 get: %s: %s", resp.Status, body)
	}

	out, err := os.Create(path)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, stallReader{resp.Body, w}); err != nil {
		_ = out.Close() // the copy's error is the one to report
		_ = os.Remove(path)
		return w.err(err, "s3 get")
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(path)
		return err
	}
	return nil
}

// DeleteObject removes a retained backup after a newer backup has completed.
func (c *s3Client) DeleteObject(ctx context.Context, key string) error {
	return c.del(ctx, c.objectURL(key), "s3 delete")
}

const emptyPayloadHash = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

// sign implements AWS Signature Version 4 for a request with a known
// payload hash.
func (c *s3Client) sign(req *http.Request, payloadHash string) {
	now := time.Now().UTC()
	amzDate := now.Format("20060102T150405Z")
	dateStamp := now.Format("20060102")

	req.Header.Set("X-Amz-Date", amzDate)
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)
	req.Header.Set("Host", req.URL.Host)

	// Canonical request. We sign host + x-amz-* only, which S3 accepts.
	signedHeaders := "host;x-amz-content-sha256;x-amz-date"
	canonicalHeaders := "host:" + req.URL.Host + "\n" +
		"x-amz-content-sha256:" + payloadHash + "\n" +
		"x-amz-date:" + amzDate + "\n"

	canonicalRequest := strings.Join([]string{
		req.Method,
		req.URL.EscapedPath(),
		req.URL.RawQuery,
		canonicalHeaders,
		signedHeaders,
		payloadHash,
	}, "\n")

	scope := strings.Join([]string{dateStamp, c.cfg.Region, "s3", "aws4_request"}, "/")
	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256",
		amzDate,
		scope,
		hashHex([]byte(canonicalRequest)),
	}, "\n")

	// Signing key derivation.
	kDate := hmacSHA256([]byte("AWS4"+c.cfg.SecretKey), dateStamp)
	kRegion := hmacSHA256(kDate, c.cfg.Region)
	kService := hmacSHA256(kRegion, "s3")
	kSigning := hmacSHA256(kService, "aws4_request")
	signature := hex.EncodeToString(hmacSHA256(kSigning, stringToSign))

	req.Header.Set("Authorization", fmt.Sprintf(
		"AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		c.cfg.AccessKey, scope, signedHeaders, signature,
	))
}

func hmacSHA256(key []byte, data string) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(data))
	return mac.Sum(nil)
}

func hashHex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
