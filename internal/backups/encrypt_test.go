package backups

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"filippo.io/age"
	"filippo.io/age/armor"

	"github.com/windlass-dev/windlass/internal/store/db"
)

func newKey(t *testing.T) *age.X25519Identity {
	t.Helper()
	id, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// openChallenge does what the owner does with age -d.
func openChallenge(t *testing.T, challenge string, id age.Identity) string {
	t.Helper()
	r, err := age.Decrypt(armor.NewReader(strings.NewReader(challenge)), id)
	if err != nil {
		t.Fatalf("open challenge: %v", err)
	}
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(b))
}

// turnOn runs the key check for ids and returns the stored keys.
func turnOn(t *testing.T, s *Service, ids ...*age.X25519Identity) []string {
	t.Helper()
	byKey := map[string]*age.X25519Identity{}
	var keys []string
	for _, id := range ids {
		k := id.Recipient().String()
		byKey[k] = id
		keys = append(keys, k)
	}
	chs, err := s.StartKeyCheck(context.Background(), keys)
	if err != nil {
		t.Fatal(err)
	}
	codes := make([]string, len(chs))
	for i, c := range chs {
		codes[i] = openChallenge(t, c.Challenge, byKey[c.Recipient])
	}
	got, err := s.FinishKeyCheck(context.Background(), codes)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestKeyCheck(t *testing.T) {
	s, _, _ := newRunEnv(t)
	ctx := context.Background()
	a, b := newKey(t), newKey(t)

	if keys, err := s.EncryptionRecipients(ctx); err != nil || keys != nil {
		t.Fatalf("default = %v, %v; want off", keys, err)
	}

	refused := map[string][]string{
		"nothing":     {" ", ""},
		"three keys":  {a.Recipient().String(), b.Recipient().String(), newKey(t).Recipient().String()},
		"not a key":   {"age1nope"},
		"a secret":    {a.String()},
		"an ssh line": {"ssh-ed25519 AAAA"},
		"a comment":   {"# laptop\n" + a.Recipient().String()},
	}
	for name, keys := range refused {
		_, err := s.StartKeyCheck(ctx, keys)
		if !errors.Is(err, ErrKeyCheck) {
			t.Errorf("%s: err = %v, want ErrKeyCheck", name, err)
		}
		if err != nil && strings.Contains(err.Error(), a.String()) {
			t.Errorf("%s: the error quotes the secret key", name)
		}
	}

	// A wrong code changes nothing, and the check stays open for a retry.
	chs, err := s.StartKeyCheck(ctx, []string{b.Recipient().String(), a.Recipient().String(), a.Recipient().String()})
	if err != nil {
		t.Fatal(err)
	}
	if len(chs) != 2 || !slices.IsSorted([]string{chs[0].Recipient, chs[1].Recipient}) {
		t.Fatalf("challenges = %d, want 2 sorted with the repeat dropped", len(chs))
	}
	if _, err := s.FinishKeyCheck(ctx, []string{"0000-0000-0000-0000", "0000-0000-0000-0000"}); !errors.Is(err, ErrKeyCheck) {
		t.Fatalf("wrong codes: %v", err)
	}
	if keys, _ := s.EncryptionRecipients(ctx); keys != nil {
		t.Fatalf("a wrong code turned encryption on: %v", keys)
	}
	// Each code only opens with its own key: swapping them fails.
	ids := map[string]*age.X25519Identity{a.Recipient().String(): a, b.Recipient().String(): b}
	c0 := openChallenge(t, chs[0].Challenge, ids[chs[0].Recipient])
	c1 := openChallenge(t, chs[1].Challenge, ids[chs[1].Recipient])
	if _, err := s.FinishKeyCheck(ctx, []string{c1, c0}); !errors.Is(err, ErrKeyCheck) {
		t.Fatalf("swapped codes: %v", err)
	}
	if _, err := s.FinishKeyCheck(ctx, []string{c0}); !errors.Is(err, ErrKeyCheck) {
		t.Fatalf("one code for two keys: %v", err)
	}
	got, err := s.FinishKeyCheck(ctx, []string{" " + strings.ToUpper(c0) + "\n", c1})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{chs[0].Recipient, chs[1].Recipient}; !slices.Equal(got, want) {
		t.Fatalf("keys = %v, want %v", got, want)
	}
	if keys, _ := s.EncryptionRecipients(ctx); !slices.Equal(keys, got) {
		t.Fatalf("stored = %v, want %v", keys, got)
	}
	// A check is used once.
	if _, err := s.FinishKeyCheck(ctx, []string{c0, c1}); !errors.Is(err, ErrKeyCheck) {
		t.Fatalf("a used check was accepted again: %v", err)
	}

	// An expired check is refused.
	if _, err := s.StartKeyCheck(ctx, []string{a.Recipient().String()}); err != nil {
		t.Fatal(err)
	}
	s.keyMu.Lock()
	s.keyCheck.expires = time.Now().Add(-time.Second)
	s.keyMu.Unlock()
	if _, err := s.FinishKeyCheck(ctx, []string{"x"}); !errors.Is(err, ErrKeyCheck) {
		t.Fatalf("expired check: %v", err)
	}

	if err := s.DisableEncryption(ctx); err != nil {
		t.Fatal(err)
	}
	if keys, _ := s.EncryptionRecipients(ctx); keys != nil {
		t.Fatalf("after turning off = %v", keys)
	}
}

func TestEncryptedBackupAndRestore(t *testing.T) {
	s, ag, q := newRunEnv(t)
	ctx := context.Background()
	plainRec, err := s.Run(ctx, "shop", "manual", "local", false)
	if err != nil {
		t.Fatal(err)
	}
	if plainRec.EncryptedTo != "" || strings.HasSuffix(plainRec.Path, ".age") {
		t.Fatalf("plain backup = %q %q", plainRec.EncryptedTo, plainRec.Path)
	}

	key, other := newKey(t), newKey(t)
	keys := turnOn(t, s, key)
	rec, err := s.Run(ctx, "shop", "manual", "local", false)
	if err != nil {
		t.Fatal(err)
	}
	if rec.EncryptedTo != keys[0] || !strings.HasSuffix(rec.Path, ".tar.gz.age") {
		t.Fatalf("encrypted backup = %q %q", rec.EncryptedTo, rec.Path)
	}
	row, err := q.GetBackup(ctx, db.GetBackupParams{Name: "shop", ID: rec.ID})
	if err != nil || row.EncryptedTo != keys[0] {
		t.Fatalf("stored encrypted_to = %q, %v", row.EncryptedTo, err)
	}
	if !slices.Equal(ag.EncryptedTo[rec.Path], keys) {
		t.Fatalf("archive made for %v, want %v", ag.EncryptedTo[rec.Path], keys)
	}

	restored := func(from int) bool {
		for _, c := range ag.Calls[from:] {
			if strings.HasPrefix(c, "fs.restore(") {
				return true
			}
		}
		return false
	}
	refused := []struct {
		name, identity, want string
	}{
		{"no key", "", "this backup is encrypted"},
		{"not a key", "hello", "not an age secret key"},
		{"another key", other.String(), "does not open this backup"},
	}
	for _, tc := range refused {
		before := len(ag.Calls)
		err := s.Restore(ctx, "shop", rec.ID, nil, tc.identity)
		if !errors.Is(err, ErrBadRestore) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want ErrBadRestore saying %q", tc.name, err, tc.want)
		}
		if err != nil && tc.identity != "" && strings.Contains(err.Error(), tc.identity) {
			t.Errorf("%s: the error quotes the key", tc.name)
		}
		// Refused from the row, before the archive is touched.
		for _, c := range ag.Calls[before:] {
			if strings.HasPrefix(c, "fs.decrypt(") || strings.HasPrefix(c, "fs.restore(") {
				t.Errorf("%s: went on to %s", tc.name, c)
			}
		}
	}

	// A tampered archive fails age's check and nothing is restored.
	ag.TamperedArchives[rec.Path] = true
	before := len(ag.Calls)
	err = s.Restore(ctx, "shop", rec.ID, nil, key.String())
	if err == nil || errors.Is(err, ErrBadRestore) || !strings.Contains(err.Error(), "nothing was restored") {
		t.Fatalf("tampered: %v", err)
	}
	if restored(before) {
		t.Fatal("a tampered archive was restored")
	}
	delete(ag.TamperedArchives, rec.Path)

	// The right key restores, and the plain copy is removed after.
	before = len(ag.Calls)
	if err := s.Restore(ctx, "shop", rec.ID, nil, "# created: today\n"+key.String()+"\n"); err != nil {
		t.Fatalf("restore with the key: %v", err)
	}
	if !restored(before) {
		t.Fatal("no restore ran")
	}
	if _, ok := ag.Archives[rec.Path+".plain"]; ok {
		t.Fatal("the decrypted copy was left behind")
	}
	if !slices.Contains(ag.Calls[before:], "fs.rmarchive("+rec.Path+".plain)") {
		t.Fatalf("no removal of the decrypted copy: %v", ag.Calls[before:])
	}

	// A plain backup made before encryption ignores the key.
	if err := s.Restore(ctx, "shop", plainRec.ID, nil, ""); err != nil {
		t.Fatalf("restore of the plain backup: %v", err)
	}
}

func TestEncryptionSettingUnreadableFailsTheBackup(t *testing.T) {
	s, _, q := newRunEnv(t)
	ctx := context.Background()
	turnOn(t, s, newKey(t))
	// A stored key age cannot parse must not give a plain archive.
	if err := q.SetSetting(ctx, db.SetSettingParams{Key: EncryptionSetting, Value: "age1broken"}); err != nil {
		t.Fatal(err)
	}
	rec, err := s.Run(ctx, "shop", "manual", "local", false)
	if err == nil {
		t.Fatalf("backup with a broken key succeeded: %+v", rec)
	}
}

// A change of keys is noticed at the backup that first uses them, once,
// even when retention has already pruned every backup before it.
func TestKeyChangeNoticedOnce(t *testing.T) {
	s, _, q := newRunEnv(t)
	ctx := context.Background()
	ch, cancel := s.bus.Subscribe("backup")
	defer cancel()
	changes := func() int {
		n := 0
		for {
			select {
			case e := <-ch:
				if e.Type == "backup.key_changed" {
					n++
				}
			default:
				return n
			}
		}
	}
	run := func() db.Backup {
		t.Helper()
		rec, err := s.Run(ctx, "shop", "scheduled", "local", false)
		if err != nil {
			t.Fatal(err)
		}
		return rec
	}
	used := func() KeysUsed {
		t.Helper()
		u, found, err := LoadKeysUsed(ctx, q)
		if err != nil || !found {
			t.Fatalf("keys used: %v, found %v", err, found)
		}
		return u
	}

	plain := run()
	if n := changes(); n != 0 {
		t.Fatalf("first plain backup sent %d changes", n)
	}
	if u := used(); u.Keys != "" || u.Changed != "" {
		t.Fatalf("first plain backup recorded %+v", u)
	}
	// Retention 1: the plain backup is gone before the encrypted one.
	if err := q.DeleteBackup(ctx, plain.ID); err != nil {
		t.Fatal(err)
	}
	keys := turnOn(t, s, newKey(t))
	run()
	if n := changes(); n != 1 {
		t.Fatalf("turning encryption on sent %d changes", n)
	}
	if u := used(); u.Keys != keys[0] || u.Previous != "" || u.Project != "shop" || u.Changed == "" {
		t.Fatalf("recorded %+v", u)
	}
	run()
	run()
	if n := changes(); n != 0 {
		t.Fatalf("the same keys sent %d changes", n)
	}
	if err := q.SetSetting(ctx, db.SetSettingParams{Key: EncryptionSetting, Value: ""}); err != nil {
		t.Fatal(err)
	}
	run()
	if n := changes(); n != 1 {
		t.Fatalf("turning encryption off sent %d changes", n)
	}
	if u := used(); u.Keys != "" || u.Previous != keys[0] {
		t.Fatalf("recorded %+v", u)
	}
}

// A backup that finishes after the keys changed again holds the old keys and
// is not recorded; the same keys in another order are no change; and a
// record that cannot be read is left alone rather than written over.
func TestKeyChangeIgnoresStaleOrderAndBadRecord(t *testing.T) {
	s, _, q := newRunEnv(t)
	ctx := context.Background()
	ch, cancel := s.bus.Subscribe("backup")
	defer cancel()
	changes := func() int {
		n := 0
		for {
			select {
			case <-ch:
				n++
			default:
				return n
			}
		}
	}
	set := func(key, value string) {
		t.Helper()
		if err := q.SetSetting(ctx, db.SetSettingParams{Key: key, Value: value}); err != nil {
			t.Fatal(err)
		}
	}
	const k1, k2, k3 = "age1aaaa", "age1bbbb", "age1cccc"

	set(EncryptionSetting, k2)
	s.noteKeys(ctx, "big", k1)
	if _, found, _ := LoadKeysUsed(ctx, q); found || changes() != 0 {
		t.Fatal("a backup holding keys no longer set was recorded")
	}
	s.noteKeys(ctx, "shop", k2)
	if u, _, _ := LoadKeysUsed(ctx, q); u.Keys != k2 || changes() != 1 {
		t.Fatalf("recorded %+v", u)
	}

	set(EncryptionSetting, k2+"\n"+k3)
	s.noteKeys(ctx, "shop", k3+"\n"+k2)
	if changes() != 1 {
		t.Fatal("adding a key was not a change")
	}
	s.noteKeys(ctx, "shop", k2+"\n"+k3)
	if n := changes(); n != 0 {
		t.Fatalf("the same keys in another order sent %d changes", n)
	}
	set(EncryptionSetting, k3)

	set(KeysUsedSetting, "{")
	s.noteKeys(ctx, "shop", k3)
	if raw, _ := q.GetSetting(ctx, KeysUsedSetting); raw != "{" || changes() != 0 {
		t.Fatalf("an unreadable record became %q", raw)
	}
}
