package auth

import (
	"bytes"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/zalando/go-keyring"
)

type goldenVector struct {
	Seed          string `json:"seed"`
	SeedHex       string `json:"seed_hex"`
	PublicKey     string `json:"public_key"`
	PublicKeyHex  string `json:"public_key_hex"`
	Method        string `json:"method"`
	Path          string `json:"path"`
	Body          string `json:"body"`
	BodySHA256    string `json:"body_sha256"`
	Time          int64  `json:"time"`
	Nonce         string `json:"nonce"`
	Device        string `json:"device"`
	SigningString string `json:"signing_string"`
	Signature     string `json:"signature"`
	RequestID     string `json:"request_id"`
	Pairing       string `json:"pairing"`
}

func TestGoldenSigningVector(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "vector.json"))
	if err != nil {
		t.Fatalf("read vector.json: %v", err)
	}
	var vec goldenVector
	if err := json.Unmarshal(raw, &vec); err != nil {
		t.Fatalf("unmarshal vector.json: %v", err)
	}

	seedFromHex, err := hex.DecodeString(vec.SeedHex)
	if err != nil {
		t.Fatalf("decode seed_hex: %v", err)
	}
	seedFromB64, err := DecodeBase64URL(vec.Seed)
	if err != nil {
		t.Fatalf("decode seed b64: %v", err)
	}
	if !bytes.Equal(seedFromHex, seedFromB64) {
		t.Fatalf("seed_hex and seed base64url differ")
	}

	priv := ed25519.NewKeyFromSeed(seedFromHex)
	pub := priv.Public().(ed25519.PublicKey)

	if got := EncodeBase64URL(pub); got != vec.PublicKey {
		t.Fatalf("public_key mismatch: got %s want %s", got, vec.PublicKey)
	}
	if got := hex.EncodeToString(pub); got != vec.PublicKeyHex {
		t.Fatalf("public_key_hex mismatch: got %s want %s", got, vec.PublicKeyHex)
	}
	if got := BodySHA256Hex([]byte(vec.Body)); got != vec.BodySHA256 {
		t.Fatalf("body_sha256 mismatch: got %s want %s", got, vec.BodySHA256)
	}

	sig, signingStr := SignRequest(priv, vec.Method, vec.Path, []byte(vec.Body), vec.Time, vec.Nonce, vec.Device)
	if signingStr != vec.SigningString {
		t.Fatalf("signing_string mismatch:\ngot:  %q\nwant: %q", signingStr, vec.SigningString)
	}
	if sig != vec.Signature {
		t.Fatalf("signature mismatch:\ngot:  %s\nwant: %s", sig, vec.Signature)
	}
	if !VerifySignature(pub, vec.Method, vec.Path, []byte(vec.Body), vec.Time, vec.Nonce, vec.Device, sig) {
		t.Fatalf("VerifySignature returned false for valid golden vector")
	}
	if VerifySignature(pub, vec.Method, vec.Path, []byte(vec.Body+"x"), vec.Time, vec.Nonce, vec.Device, sig) {
		t.Fatalf("VerifySignature returned true for tampered body")
	}

	if got := PairingCode(pub, vec.RequestID); got != vec.Pairing {
		t.Fatalf("pairing mismatch: got %s want %s", got, vec.Pairing)
	}
}

func TestNormalizeBaseURL(t *testing.T) {
	cases := []struct {
		in      string
		wantURL string
		wantErr bool
	}{
		{"", DefaultBaseURL, false},
		{"https://lottery.astroqore.org/", "https://lottery.astroqore.org", false},
		{"http://localhost:8080/", "http://localhost:8080", false},
		{"http://127.0.0.1:9000", "http://127.0.0.1:9000", false},
		{"http://[::1]:8080", "http://[::1]:8080", false},
		{"http://example.com", "", true},
		{"http://lottery.astroqore.org", "", true},
		{"ftp://localhost:21", "", true},
		{"https://user:pass@example.com", "", true},
		{"https://example.com?a=1", "", true},
	}
	for _, tc := range cases {
		got, _, err := NormalizeBaseURL(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("NormalizeBaseURL(%q): expected error, got %q", tc.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("NormalizeBaseURL(%q): unexpected error: %v", tc.in, err)
			continue
		}
		if got != tc.wantURL {
			t.Errorf("NormalizeBaseURL(%q): got %q want %q", tc.in, got, tc.wantURL)
		}
	}
}

func TestStorePermissionsAndKeyringFallback(t *testing.T) {
	keyring.MockInit()
	cfgDir := t.TempDir()
	cacheDir := t.TempDir()
	var stderr bytes.Buffer
	store := NewStore(cfgDir, cacheDir, &stderr)

	_, priv, err := GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	st := &ProfileState{
		URL:      "https://lottery.astroqore.org",
		DeviceID: "dev-1",
		UserID:   12345,
		UserName: "aq",
		Mode:     "rw",
	}
	if err := store.SaveProfile("default", st); err != nil {
		t.Fatalf("SaveProfile: %v", err)
	}
	profPath, _ := store.ProfilePath("default")
	if runtime.GOOS != "windows" {
		info, err := os.Stat(profPath)
		if err != nil {
			t.Fatal(err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("profile file perm = %o, want 0600", perm)
		}
	}

	// Save key in mock keyring -> no fallback file, no stderr warning.
	if err := store.SaveKey("default", "lottery.astroqore.org", priv); err != nil {
		t.Fatalf("SaveKey keyring: %v", err)
	}
	if stderr.Len() != 0 {
		t.Fatalf("unexpected stderr on keyring success: %s", stderr.String())
	}
	loaded, err := store.LoadKey("default", "lottery.astroqore.org")
	if err != nil || !bytes.Equal(loaded.Seed(), priv.Seed()) {
		t.Fatalf("LoadKey from keyring failed: %v", err)
	}

	// Simulate unavailable keyring -> fallback to 0600 file and stderr notice without leaking key.
	keyring.MockInitWithError(errors.New("dbus unavailable"))
	stderr.Reset()
	if err := store.SaveKey("alt", "lottery.astroqore.org", priv); err != nil {
		t.Fatalf("SaveKey fallback: %v", err)
	}
	notice := stderr.String()
	if !strings.Contains(notice, "0600") {
		t.Fatalf("expected stderr notice about 0600 fallback, got %q", notice)
	}
	if strings.Contains(notice, EncodePrivateKey(priv)) {
		t.Fatalf("private key leaked to stderr!")
	}

	fbPath, _ := store.fallbackKeyPath("alt", "lottery.astroqore.org", false)
	if runtime.GOOS != "windows" {
		info, err := os.Stat(fbPath)
		if err != nil {
			t.Fatal(err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("fallback key file perm = %o, want 0600", perm)
		}
	}
	loadedFB, err := store.LoadKey("alt", "lottery.astroqore.org")
	if err != nil || !bytes.Equal(loadedFB.Seed(), priv.Seed()) {
		t.Fatalf("LoadKey from fallback failed: %v", err)
	}
}
