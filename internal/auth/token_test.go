package auth

import (
	"bytes"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
	"time"
)

var testKey = []byte("0123456789abcdef0123456789abcdef")

func TestTokenRoundTrip(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	claims := Claims{SessionID: "abc123", UserID: 42, ExpiresAt: now.Add(time.Hour).Unix()}

	token, err := SignToken(testKey, claims)
	if err != nil {
		t.Fatalf("SignToken: %v", err)
	}
	got, err := VerifyToken(testKey, token, now)
	if err != nil {
		t.Fatalf("VerifyToken: %v", err)
	}
	if got != claims {
		t.Errorf("claims = %+v, want %+v", got, claims)
	}
}

func TestExpiredToken(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	token, _ := SignToken(testKey, Claims{SessionID: "x", ExpiresAt: now.Add(-time.Minute).Unix()})
	if _, err := VerifyToken(testKey, token, now); !errors.Is(err, ErrInvalidToken) {
		t.Errorf("expired token verified: %v", err)
	}
}

func TestTamperedToken(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	token, _ := SignToken(testKey, Claims{SessionID: "abc", UserID: 1, ExpiresAt: now.Add(time.Hour).Unix()})

	// Flip a character in the payload segment.
	parts := strings.Split(token, ".")
	payload := []byte(parts[1])
	payload[0] ^= 1
	tampered := parts[0] + "." + string(payload) + "." + parts[2]

	if _, err := VerifyToken(testKey, tampered, now); !errors.Is(err, ErrInvalidToken) {
		t.Errorf("tampered token verified: %v", err)
	}
}

func TestWrongKey(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	token, _ := SignToken(testKey, Claims{SessionID: "abc", ExpiresAt: now.Add(time.Hour).Unix()})
	otherKey := []byte("ffffffffffffffffffffffffffffffff")
	if _, err := VerifyToken(otherKey, token, now); !errors.Is(err, ErrInvalidToken) {
		t.Errorf("token verified with wrong key: %v", err)
	}
}

func TestNewSessionIDUnique(t *testing.T) {
	a, err := NewSessionID()
	if err != nil {
		t.Fatal(err)
	}
	b, _ := NewSessionID()
	if a == b {
		t.Error("session ids collide")
	}
	if len(a) != 32 {
		t.Errorf("id length = %d, want 32 hex chars", len(a))
	}
}

// A token has one spelling. Base64 leaves unused low bits in the last
// character of a signature, and Go's decoder skips CR and LF anywhere, so
// a lenient check would verify other spellings of the same signature. (A
// respelt payload already fails: the MAC covers its text.)
func TestTokenHasOneSpelling(t *testing.T) {
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
	now := time.Unix(1_700_000_000, 0)
	token, err := SignToken(testKey, Claims{SessionID: "abc", UserID: 1, ExpiresAt: now.Add(time.Hour).Unix()})
	if err != nil {
		t.Fatal(err)
	}
	head, sig := token[:strings.LastIndexByte(token, '.')+1], token[strings.LastIndexByte(token, '.')+1:]
	last := strings.IndexByte(alphabet, sig[len(sig)-1])
	padBit := sig[:len(sig)-1] + string(alphabet[last^1])
	for name, respelt := range map[string]string{
		"unused bit set": padBit,
		"LF inside":      sig[:10] + "\n" + sig[10:],
		"CR LF at end":   sig + "\r\n",
		"CR at start":    "\r" + sig,
	} {
		want, _ := base64.RawURLEncoding.DecodeString(sig)
		got, err := base64.RawURLEncoding.DecodeString(respelt)
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("%s: respelt to different bytes; the test is wrong", name)
		}
		if _, err := VerifyToken(testKey, head+respelt, now); !errors.Is(err, ErrInvalidToken) {
			t.Errorf("%s: token verified (%v)", name, err)
		}
	}
}
