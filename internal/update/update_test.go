package update

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func server(t *testing.T, binary []byte, sum string) *Updater {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/releases/latest":
			http.Redirect(w, r, "/releases/tag/v1.2.3", http.StatusFound)
		case "/releases/download/v1.2.3/SHA256SUMS":
			_, _ = w.Write([]byte(sum + "  aqbot-cli_linux_amd64\nffff  other\n"))
		case "/releases/download/v1.2.3/aqbot-cli_linux_amd64":
			_, _ = w.Write(binary)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	u, err := New(srv.URL + "/releases")
	if err != nil {
		t.Fatal(err)
	}
	u.GOOS, u.GOARCH = "linux", "amd64"
	return u
}

func TestLatestDownloadAndReplace(t *testing.T) {
	binary := []byte("new build")
	sum := sha256.Sum256(binary)
	u := server(t, binary, hex.EncodeToString(sum[:]))
	version, err := u.Latest(context.Background())
	if err != nil || version != "1.2.3" {
		t.Fatalf("latest = %q, %v", version, err)
	}
	data, err := u.Download(context.Background(), version)
	if err != nil || string(data) != "new build" {
		t.Fatalf("download = %q, %v", data, err)
	}
	target := filepath.Join(t.TempDir(), "aqbot-cli")
	if err := os.WriteFile(target, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := Replace(target, data); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(target)
	info, _ := os.Stat(target)
	if string(got) != "new build" || info.Mode().Perm()&0o100 == 0 {
		t.Fatalf("replaced = %q mode %v", got, info.Mode())
	}
}

func TestTamperedOrMissingBuildIsRefused(t *testing.T) {
	u := server(t, []byte("tampered"), strings.Repeat("0", 64))
	if _, err := u.Download(context.Background(), "1.2.3"); err == nil || !strings.Contains(err.Error(), "校验失败") {
		t.Fatalf("a build that does not match its checksum must be refused, got %v", err)
	}
	u.GOARCH = "riscv64"
	if _, err := u.Download(context.Background(), "1.2.3"); err == nil {
		t.Fatal("a platform without a build must be refused")
	}
	if _, err := u.Download(context.Background(), "../../x"); err == nil {
		t.Fatal("a version that is not a version must be refused")
	}
	if _, err := New("http://example.com/releases"); err == nil {
		t.Fatal("plain http to another host must be refused")
	}
}
