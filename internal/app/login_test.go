package app

import (
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/AstroQore/aqbot-cli/internal/api"
	"github.com/AstroQore/aqbot-cli/internal/auth"
)

func TestRepeatedLoginKeepsTheOldDeviceUntilTheNewOneIsStored(t *testing.T) {
	t.Setenv("AQBOT_KEY_STORE", "file")
	dir := t.TempDir()
	a := &App{Stdout: io.Discard, Stderr: io.Discard, Store: auth.NewStore(dir, t.TempDir(), io.Discard)}
	opts := GlobalOpts{Profile: "default", Format: "json"}
	login := func(device string) ([]byte, int) {
		_, priv, err := auth.GenerateKeyPair()
		if err != nil {
			t.Fatal(err)
		}
		return priv.Seed(), a.persistCompletedLogin(opts, "https://example.test", "example.test", "mac", &api.LoginCompleteData{DeviceID: device}, priv, "")
	}
	check := func(device string, seed []byte) {
		t.Helper()
		sess, err := a.loadActiveSession(opts)
		if err != nil || sess.Profile.DeviceID != device || string(sess.PrivKey.Seed()) != string(seed) {
			t.Fatalf("want device %s with its own key, got %+v %v", device, sess, err)
		}
	}
	first, code := login("one")
	if code != ExitOK {
		t.Fatal(code)
	}
	check("one", first)

	// A directory in place of the profile's directory entry makes saving it fail.
	profile := filepath.Join(dir, "default.json")
	saved, err := os.ReadFile(profile)
	if err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(profile)
	if err := os.MkdirAll(filepath.Join(profile, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, code := login("two"); code == ExitOK {
		t.Fatal("login must report that it was not stored")
	}
	_ = os.RemoveAll(profile)
	if err := os.WriteFile(profile, saved, 0o600); err != nil {
		t.Fatal(err)
	}
	check("one", first)

	third, code := login("three")
	if code != ExitOK {
		t.Fatal(code)
	}
	check("three", third)
	if _, err := a.Store.LoadKey("default", keySlot("example.test", "one")); err == nil {
		t.Fatal("the replaced device's key must be gone")
	}
}
