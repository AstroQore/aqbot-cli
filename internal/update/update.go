// Package update finds, verifies and installs released builds of aqbot-cli.
package update

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// DefaultBase is where releases are published; AQBOT_RELEASE_URL overrides it.
const DefaultBase = "https://github.com/AstroQore/aqbot-cli/releases"

const maxBinaryBytes = 64 << 20

// Updater downloads release assets from Base.
type Updater struct {
	Base   string
	HTTP   *http.Client
	GOOS   string
	GOARCH string
}

// New returns an Updater for this platform. Only https is accepted, except on this machine.
func New(base string) (*Updater, error) {
	if base == "" {
		base = DefaultBase
	}
	u, err := url.Parse(base)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("无效的发布地址: %s", base)
	}
	local := u.Hostname() == "127.0.0.1" || u.Hostname() == "localhost" || u.Hostname() == "::1"
	if u.Scheme != "https" && !(u.Scheme == "http" && local) {
		return nil, fmt.Errorf("发布地址必须使用 https: %s", base)
	}
	return &Updater{
		Base: strings.TrimRight(base, "/"), GOOS: runtime.GOOS, GOARCH: runtime.GOARCH,
		HTTP: &http.Client{Timeout: 5 * time.Minute},
	}, nil
}

// AssetName is the file a platform's build is published as.
func AssetName(goos, goarch string) string {
	name := fmt.Sprintf("aqbot-cli_%s_%s", goos, goarch)
	if goos == "windows" {
		name += ".exe"
	}
	return name
}

// Latest returns the newest released version, without the leading "v".
func (u *Updater) Latest(ctx context.Context) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.Base+"/latest", nil)
	if err != nil {
		return "", err
	}
	// Without an Accept header the hosting site can answer from an older cached copy for a while
	// after a release; this is the request the install script's curl makes.
	req.Header.Set("Accept", "*/*")
	// The hosting site answers with a redirect to the tag's page; the tag is all that is needed.
	client := *u.HTTP
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	location := resp.Header.Get("Location")
	tag := path.Base(location)
	if resp.StatusCode < 300 || resp.StatusCode > 399 || !strings.Contains(location, "/tag/") || !validTag(tag) {
		return "", fmt.Errorf("没有找到已发布的版本 (HTTP %d)", resp.StatusCode)
	}
	return strings.TrimPrefix(tag, "v"), nil
}

func validTag(tag string) bool {
	if len(tag) < 2 || len(tag) > 40 || tag[0] != 'v' {
		return false
	}
	for _, r := range tag[1:] {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r == '.' || r == '-') {
			return false
		}
	}
	return true
}

func (u *Updater) get(ctx context.Context, name, version string, limit int64) ([]byte, error) {
	if !validTag("v" + version) {
		return nil, fmt.Errorf("无效的版本号: %s", version)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/download/v%s/%s", u.Base, version, name), nil)
	if err != nil {
		return nil, err
	}
	resp, err := u.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("下载 %s 失败 (HTTP %d)", name, resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%s 超过大小上限", name)
	}
	return data, nil
}

// Download returns the verified build of version for this platform.
func (u *Updater) Download(ctx context.Context, version string) ([]byte, error) {
	name := AssetName(u.GOOS, u.GOARCH)
	sums, err := u.get(ctx, "SHA256SUMS", version, 1<<20)
	if err != nil {
		return nil, err
	}
	want := ""
	for _, line := range strings.Split(string(sums), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && strings.TrimPrefix(fields[1], "*") == name {
			want = strings.ToLower(fields[0])
		}
	}
	if len(want) != 64 {
		return nil, fmt.Errorf("版本 %s 没有适用于 %s/%s 的构建", version, u.GOOS, u.GOARCH)
	}
	data, err := u.get(ctx, name, version, maxBinaryBytes)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != want {
		return nil, errors.New("下载内容校验失败，已放弃更新")
	}
	return data, nil
}

// Replace swaps the program at target for data, leaving the old one in place on any failure.
func Replace(target string, data []byte) error {
	if resolved, err := filepath.EvalSymlinks(target); err == nil {
		target = resolved
	}
	dir := filepath.Dir(target)
	tmp, err := os.CreateTemp(dir, ".aqbot-cli-*")
	if err != nil {
		return fmt.Errorf("无法写入 %s（可能需要更高权限）: %w", dir, err)
	}
	name := tmp.Name()
	defer os.Remove(name)
	if _, err = io.Copy(tmp, bytes.NewReader(data)); err == nil {
		err = tmp.Chmod(0o755)
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if runtime.GOOS == "windows" {
		// A running program cannot be overwritten there, only moved aside.
		old := target + ".old"
		_ = os.Remove(old)
		if err := os.Rename(target, old); err != nil {
			return err
		}
		if err := os.Rename(name, target); err != nil {
			_ = os.Rename(old, target)
			return err
		}
		return nil
	}
	return os.Rename(name, target)
}
