package backups

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"filippo.io/age"
	"filippo.io/age/armor"

	"github.com/windlass-dev/windlass/internal/events"
	"github.com/windlass-dev/windlass/internal/store/db"
)

// EncryptionSetting is the settings key for the age public keys new
// backups are encrypted to, one per line. Empty, the default, leaves
// backups plain. It is set only by FinishKeyCheck, so a key is in use only
// once its owner has shown they hold its secret key.
const EncryptionSetting = "backups_encryption_recipients"

const (
	// maxRecipients is a key and an optional recovery key.
	maxRecipients = 2
	// keyCheckTTL is how long a key check waits for its codes.
	keyCheckTTL = 30 * time.Minute
)

// ErrKeyCheck is a key or code the key check refuses; the message says why.
var ErrKeyCheck = errors.New("key check")

func keyCheckErr(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrKeyCheck, fmt.Sprintf(format, args...))
}

// KeyChallenge is a random code encrypted to one key, armored, for its
// owner to open with age -d.
type KeyChallenge struct {
	Recipient string `json:"recipient"`
	Challenge string `json:"challenge"`
}

// keyCheck is a check waiting for its codes: the keys, and the SHA-256 of
// each key's code, never the code itself.
type keyCheck struct {
	recipients []string
	codes      [][sha256.Size]byte
	expires    time.Time
}

// EncryptionRecipients returns the keys new backups are encrypted to, or
// none.
func (s *Service) EncryptionRecipients(ctx context.Context) ([]string, error) {
	raw, err := s.q.GetSetting(ctx, EncryptionSetting)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return SplitKeys(raw), nil
}

// SplitKeys splits a stored list of age keys, one per line.
func SplitKeys(raw string) []string {
	var keys []string
	for line := range strings.Lines(raw) {
		if k := strings.TrimSpace(line); k != "" {
			keys = append(keys, k)
		}
	}
	return keys
}

// normaliseKeys checks each entry is one age public key, drops repeats and
// sorts them, so the same keys always store the same way.
func normaliseKeys(keys []string) ([]string, []age.Recipient, error) {
	var out []string
	for _, k := range keys {
		k = strings.TrimSpace(k)
		if k != "" && !slices.Contains(out, k) {
			out = append(out, k)
		}
	}
	if len(out) == 0 {
		return nil, nil, keyCheckErr("paste an age public key (age1...)")
	}
	if len(out) > maxRecipients {
		return nil, nil, keyCheckErr("use one key, or one key and a recovery key")
	}
	slices.Sort(out)
	rs := make([]age.Recipient, 0, len(out))
	for i, k := range out {
		if strings.HasPrefix(k, "AGE-SECRET-KEY-") {
			return nil, nil, keyCheckErr("that is a secret key; paste the public key (age1...) that age-keygen prints with it, and keep the secret key off the server")
		}
		// One key per entry: ParseRecipients skips # lines, so a comment
		// would be stored with the key and break every backup after.
		parsed, err := age.ParseRecipients(strings.NewReader(k))
		if err != nil || len(parsed) != 1 || strings.ContainsAny(k, " \t\r\n#") {
			return nil, nil, keyCheckErr("key %d is not an age public key (age1...)", i+1)
		}
		rs = append(rs, parsed[0])
	}
	// age refuses some mixes, such as a post-quantum key with a classic
	// one; finding out now beats a failed backup.
	if w, err := age.Encrypt(io.Discard, rs...); err != nil {
		return nil, nil, keyCheckErr("these keys cannot be used together: %v", err)
	} else if err := w.Close(); err != nil {
		return nil, nil, err
	}
	return out, rs, nil
}

// StartKeyCheck encrypts a random code to each key on its own and returns
// them. Encryption is not turned on until FinishKeyCheck gets every code
// back, which proves each key's owner can open what it encrypts. A new
// check replaces one still waiting.
func (s *Service) StartKeyCheck(ctx context.Context, keys []string) ([]KeyChallenge, error) {
	norm, rs, err := normaliseKeys(keys)
	if err != nil {
		return nil, err
	}
	check := &keyCheck{recipients: norm, expires: time.Now().Add(keyCheckTTL)}
	out := make([]KeyChallenge, 0, len(norm))
	for i, r := range rs {
		raw := make([]byte, 8)
		if _, err := rand.Read(raw); err != nil {
			return nil, err
		}
		code := hex.EncodeToString(raw)
		code = code[:4] + "-" + code[4:8] + "-" + code[8:12] + "-" + code[12:]
		var buf bytes.Buffer
		aw := armor.NewWriter(&buf)
		w, err := age.Encrypt(aw, r)
		if err != nil {
			return nil, err
		}
		if _, err := io.WriteString(w, code+"\n"); err != nil {
			return nil, err
		}
		if err := w.Close(); err != nil {
			return nil, err
		}
		if err := aw.Close(); err != nil {
			return nil, err
		}
		check.codes = append(check.codes, sha256.Sum256([]byte(code)))
		out = append(out, KeyChallenge{Recipient: norm[i], Challenge: buf.String()})
	}
	s.keyMu.Lock()
	s.keyCheck = check
	s.keyMu.Unlock()
	return out, nil
}

// FinishKeyCheck compares the codes, one per key in the order
// StartKeyCheck returned them, and on a match makes those keys the ones new
// backups are encrypted to. It returns the keys.
func (s *Service) FinishKeyCheck(ctx context.Context, codes []string) ([]string, error) {
	s.keyMu.Lock()
	defer s.keyMu.Unlock()
	check := s.keyCheck
	if check == nil || time.Now().After(check.expires) {
		s.keyCheck = nil
		return nil, keyCheckErr("no key check is waiting, or it ran out after %d minutes; start again", int(keyCheckTTL.Minutes()))
	}
	if len(codes) != len(check.codes) {
		return nil, keyCheckErr("send one code for each of the %d keys", len(check.codes))
	}
	for i, c := range codes {
		got := sha256.Sum256([]byte(strings.ToLower(strings.TrimSpace(c))))
		if subtle.ConstantTimeCompare(got[:], check.codes[i][:]) != 1 {
			return nil, keyCheckErr("the code for key %d does not match; open its challenge with that key's secret key", i+1)
		}
	}
	if err := s.q.SetSetting(ctx, db.SetSettingParams{Key: EncryptionSetting, Value: strings.Join(check.recipients, "\n")}); err != nil {
		return nil, err
	}
	s.keyCheck = nil
	return check.recipients, nil
}

// DisableEncryption makes new backups plain again. Backups already made
// stay encrypted.
func (s *Service) DisableEncryption(ctx context.Context) error {
	s.keyMu.Lock()
	s.keyCheck = nil
	s.keyMu.Unlock()
	return s.q.SetSetting(ctx, db.SetSettingParams{Key: EncryptionSetting, Value: ""})
}

// identityOpens reports whether any key in identity, an age secret key
// file's text, is the secret key of one of recipients. The error never
// quotes the identity.
func identityOpens(identity string, recipients []string) (bool, error) {
	ids, err := age.ParseIdentities(strings.NewReader(identity))
	if err != nil {
		return false, errors.New("that is not an age secret key (AGE-SECRET-KEY-1...)")
	}
	for _, id := range ids {
		var pub string
		switch k := id.(type) {
		case *age.X25519Identity:
			pub = k.Recipient().String()
		case *age.HybridIdentity:
			pub = k.Recipient().String()
		}
		if pub != "" && slices.Contains(recipients, pub) {
			return true, nil
		}
	}
	return false, nil
}

// ShortKey shortens an age public key for a message: its start and end.
func ShortKey(k string) string {
	if len(k) <= 20 {
		return k
	}
	return k[:10] + "…" + k[len(k)-6:]
}

// sameKeys reports whether two stored key lists hold the same keys, in
// any order.
func sameKeys(a, b string) bool {
	x, y := SplitKeys(a), SplitKeys(b)
	slices.Sort(x)
	slices.Sort(y)
	return slices.Equal(x, y)
}

// KeysUsedSetting is the settings key for the keys the last finished
// backup was encrypted to, and when they last changed.
const KeysUsedSetting = "backups_encryption_last_used"

// KeysUsed is the KeysUsedSetting record. Changed is when a finished
// backup was first encrypted to Keys rather than Previous, by Project's
// backup; empty when nothing has changed since Windlass began recording.
type KeysUsed struct {
	Keys     string `json:"keys"`
	Previous string `json:"previous"`
	Project  string `json:"project"`
	Changed  string `json:"changed"`
}

// LoadKeysUsed reads the record; found is false before the first
// finished backup.
func LoadKeysUsed(ctx context.Context, q *db.Queries) (rec KeysUsed, found bool, err error) {
	raw, err := q.GetSetting(ctx, KeysUsedSetting)
	if errors.Is(err, sql.ErrNoRows) {
		return KeysUsed{}, false, nil
	}
	if err != nil {
		return KeysUsed{}, false, err
	}
	if err := json.Unmarshal([]byte(raw), &rec); err != nil {
		return KeysUsed{}, false, fmt.Errorf("read %s: %w", KeysUsedSetting, err)
	}
	return rec, true, nil
}

// noteKeys compares the keys a finished backup was encrypted to with the
// last finished backup's, of any project, since one setting holds the keys
// for every project. On a change it records the new keys and publishes
// backup.key_changed, which alerts sends at once, so a key swapped by
// someone else is seen even if retention prunes the backup before it. The
// first backup Windlass records is a change only when it is encrypted.
//
// A backup reads the keys as it starts, so one that finishes after the
// setting changed again holds old keys; it is not recorded, or a long
// backup finishing late would undo the record and alert twice.
func (s *Service) noteKeys(ctx context.Context, project, keys string) {
	s.usedMu.Lock()
	defer s.usedMu.Unlock()
	now, err := s.EncryptionRecipients(ctx)
	if err != nil {
		s.logger.Warn("read the backup encryption keys", "error", err)
		return
	}
	if !sameKeys(strings.Join(now, "\n"), keys) {
		return
	}
	last, found, err := LoadKeysUsed(ctx, s.q)
	if err != nil {
		s.logger.Warn("read the keys the last backup used", "error", err)
		return
	}
	if found && sameKeys(last.Keys, keys) {
		return
	}
	rec := KeysUsed{Keys: keys, Previous: last.Keys, Project: project}
	changed := found || keys != ""
	if changed {
		rec.Changed = time.Now().UTC().Format(time.RFC3339)
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		s.logger.Warn("record the keys a backup used", "error", err)
		return
	}
	if err := s.q.SetSetting(ctx, db.SetSettingParams{Key: KeysUsedSetting, Value: string(raw)}); err != nil {
		s.logger.Warn("record the keys a backup used", "error", err)
		return
	}
	if changed {
		s.bus.Publish(events.Event{Topic: "backup", Type: "backup.key_changed", Resource: project})
	}
}
