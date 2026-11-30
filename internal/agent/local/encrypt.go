package local

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"filippo.io/age"

	"github.com/windlass-dev/windlass/internal/agent"
)

// decryptPrefix starts the name of a decrypted archive, so a file a crash
// left is plainly ours and removeLeftovers deletes it at the next start.
const decryptPrefix = ".windlass-decrypt-"

// parseRecipients parses age public keys, one per entry.
func parseRecipients(keys []string) ([]age.Recipient, error) {
	var out []age.Recipient
	for _, k := range keys {
		rs, err := age.ParseRecipients(strings.NewReader(k))
		if err != nil {
			return nil, fmt.Errorf("age recipient %q: %w", k, err)
		}
		out = append(out, rs...)
	}
	return out, nil
}

func (f fsLocal) DecryptArchive(ctx context.Context, archivePath, identity string) (string, error) {
	path, err := f.inBackupsDir(archivePath)
	if err != nil {
		return "", err
	}
	// The parse error is not wrapped: it can quote the key.
	ids, err := age.ParseIdentities(strings.NewReader(identity))
	if err != nil {
		return "", agent.ErrNotAKey
	}
	in, err := os.Open(path) // #nosec G304 -- inBackupsDir checked the path
	if err != nil {
		return "", err
	}
	defer in.Close()
	r, err := age.Decrypt(in, ids...)
	if err != nil {
		var noMatch *age.NoIdentityMatchError
		if errors.As(err, &noMatch) {
			return "", agent.ErrWrongKey
		}
		return "", fmt.Errorf("the archive is not a readable age file: %w", err)
	}
	backups := f.l.backupsDir()
	out, err := os.CreateTemp(backups, decryptPrefix+"*")
	if err != nil {
		return "", err
	}
	err = copyDecrypted(ctx, out, r)
	if cerr := out.Close(); err == nil && cerr != nil {
		err = fmt.Errorf("%w: %w", errDecryptWrite, cerr)
	}
	if err != nil {
		_ = os.Remove(out.Name())
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if errors.Is(err, errDecryptWrite) {
			return "", err
		}
		return "", fmt.Errorf("the archive failed age's authentication check, so it was damaged or changed after the backup: %w", err)
	}
	return out.Name(), nil
}

// errDecryptWrite is a decrypted archive that could not be written: the
// backups disk, not the archive.
var errDecryptWrite = errors.New("could not write the decrypted archive in the backups directory; check its free disk")

// copyDecrypted copies age's plaintext to out. age checks each 64 KiB
// chunk as it is read and that the last chunk is marked as last, so a copy
// that ends without error read every byte the backup wrote and nothing
// else. A write that fails is wrapped in errDecryptWrite, so a full disk is
// not reported as a changed archive.
func copyDecrypted(ctx context.Context, out io.Writer, r io.Reader) error {
	w := &recordWrites{w: out}
	_, err := io.Copy(w, ctxReader{ctx, r})
	if w.err != nil {
		return fmt.Errorf("%w: %w", errDecryptWrite, w.err)
	}
	return err
}

// recordWrites keeps the first error its writer returned.
type recordWrites struct {
	w   io.Writer
	err error
}

func (r *recordWrites) Write(p []byte) (int, error) {
	n, err := r.w.Write(p)
	if err != nil && r.err == nil {
		r.err = err
	}
	return n, err
}
