package auth

import (
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/zalando/go-keyring"
)

const (
	DefaultBaseURL = "https://lottery.astroqore.org"
	DefaultProfile = "default"
	KeyringService = "aqbot-cli"
)

// ProfileState holds non-secret profile metadata persisted at 0600.
type ProfileState struct {
	URL        string `json:"url"`
	DeviceID   string `json:"device_id"`
	DeviceName string `json:"device_name,omitempty"`
	UserID     int64  `json:"user_id,omitempty"`
	UserName   string `json:"user_name,omitempty"`
	Mode       string `json:"mode,omitempty"`
	ExpiresAt  string `json:"expires_at,omitempty"`
}

// PendingLogin holds in-flight two-step login state created by `login --start`.
type PendingLogin struct {
	URL        string `json:"url"`
	RequestID  string `json:"request_id"`
	Pairing    string `json:"pairing"`
	Link       string `json:"link"`
	DeviceName string `json:"device_name,omitempty"`
	PublicKey  string `json:"public_key"`
	ExpiresAt  int64  `json:"expires_at,omitempty"`
}

// Store manages profile metadata, private keys (keyring + 0600 fallback), and cache paths.
type Store struct {
	ConfigDir string
	CacheDir  string
	Stderr    io.Writer
}

// NewStore returns a Store using default OS config/cache directories unless overridden.
func NewStore(configDir, cacheDir string, stderr io.Writer) *Store {
	return &Store{
		ConfigDir: configDir,
		CacheDir:  cacheDir,
		Stderr:    stderr,
	}
}

// NormalizeBaseURL validates and normalizes the server base URL.
// Non-localhost addresses must use https.
func NormalizeBaseURL(raw string) (normalized string, host string, err error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		trimmed = DefaultBaseURL
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", "", fmt.Errorf("无效的服务地址: %w", err)
	}
	if u.Scheme == "" || u.Host == "" {
		return "", "", errors.New("服务地址必须包含协议和主机名")
	}
	if u.User != nil {
		return "", "", errors.New("服务地址不允许包含认证信息")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return "", "", errors.New("服务地址不允许包含查询参数或片段")
	}
	scheme := strings.ToLower(u.Scheme)
	hostname := strings.ToLower(u.Hostname())
	switch scheme {
	case "https":
		// allowed
	case "http":
		if !isLocalhost(hostname) {
			return "", "", fmt.Errorf("非本机服务地址必须使用 https: %s", trimmed)
		}
	default:
		return "", "", fmt.Errorf("不支持的协议 %q，仅支持 https（本机允许 http）", scheme)
	}
	u.Scheme = scheme
	u.Path = strings.TrimRight(u.Path, "/")
	return u.String(), u.Host, nil
}

func isLocalhost(hostname string) bool {
	return hostname == "localhost" || hostname == "127.0.0.1" || hostname == "::1"
}

// ValidateProfileName checks that a profile name is safe for use in file paths.
func ValidateProfileName(profile string) error {
	if profile == "" {
		return errors.New("profile 名称不能为空")
	}
	if len(profile) > 64 {
		return errors.New("profile 名称过长")
	}
	if profile == "." || profile == ".." || strings.Contains(profile, "..") {
		return fmt.Errorf("非法 profile 名称: %q", profile)
	}
	for _, r := range profile {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.') {
			return fmt.Errorf("非法 profile 名称: %q", profile)
		}
	}
	return nil
}

func (s *Store) resolveConfigDir() (string, error) {
	if s.ConfigDir != "" {
		return s.ConfigDir, nil
	}
	base, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("获取配置目录失败: %w", err)
	}
	return filepath.Join(base, "aqbot-cli"), nil
}

func (s *Store) resolveCacheDir() (string, error) {
	if s.CacheDir != "" {
		return s.CacheDir, nil
	}
	base, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("获取缓存目录失败: %w", err)
	}
	return filepath.Join(base, "aqbot-cli"), nil
}

func (s *Store) ProfilePath(profile string) (string, error) {
	if err := ValidateProfileName(profile); err != nil {
		return "", err
	}
	dir, err := s.resolveConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, profile+".json"), nil
}

func (s *Store) pendingProfilePath(profile string) (string, error) {
	if err := ValidateProfileName(profile); err != nil {
		return "", err
	}
	dir, err := s.resolveConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, profile+".pending.json"), nil
}

func (s *Store) fallbackKeyPath(profile, host string, pending bool) (string, error) {
	if err := ValidateProfileName(profile); err != nil {
		return "", err
	}
	dir, err := s.resolveConfigDir()
	if err != nil {
		return "", err
	}
	safeHost := sanitizeFilenamePart(host)
	suffix := ".key"
	if pending {
		suffix = ".pending.key"
	}
	return filepath.Join(dir, profile+"@"+safeHost+suffix), nil
}

// CatalogCachePath returns os.UserCacheDir()/aqbot-cli/<profile>-<device_id>.json.
func (s *Store) CatalogCachePath(profile, deviceID string) (string, error) {
	if err := ValidateProfileName(profile); err != nil {
		return "", err
	}
	dir, err := s.resolveCacheDir()
	if err != nil {
		return "", err
	}
	safeDev := sanitizeFilenamePart(deviceID)
	if safeDev == "" {
		return "", errors.New("device_id 不能为空")
	}
	return filepath.Join(dir, profile+"-"+safeDev+".json"), nil
}

func sanitizeFilenamePart(in string) string {
	var b strings.Builder
	for _, r := range in {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return strings.Trim(b.String(), ".")
}

func fileKeyStore() bool { return os.Getenv("AQBOT_KEY_STORE") == "file" }

func keyringAccount(profile, host string, pending bool) string {
	acc := profile + "@" + host
	if pending {
		acc += ":pending"
	}
	return acc
}

// LoadProfile reads non-secret profile metadata.
func (s *Store) LoadProfile(profile string) (*ProfileState, error) {
	p, err := s.ProfilePath(profile)
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return nil, err
	}
	var st ProfileState
	if err := json.Unmarshal(raw, &st); err != nil {
		return nil, fmt.Errorf("解析配置文件失败: %w", err)
	}
	return &st, nil
}

// SaveProfile persists non-secret profile metadata with 0600 permissions.
func (s *Store) SaveProfile(profile string, st *ProfileState) error {
	p, err := s.ProfilePath(profile)
	if err != nil {
		return err
	}
	raw, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	return WriteFileAtomic0600(p, raw)
}

// DeleteProfile deletes the profile metadata file.
func (s *Store) DeleteProfile(profile string) error {
	p, err := s.ProfilePath(profile)
	if err != nil {
		return err
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// SaveKey stores the Ed25519 private key in the OS keyring, falling back to a 0600 file.
func (s *Store) SaveKey(profile, host string, priv ed25519.PrivateKey) error {
	return s.saveKeyInternal(profile, host, priv, false)
}

func (s *Store) saveKeyInternal(profile, host string, priv ed25519.PrivateKey, pending bool) error {
	encoded := EncodePrivateKey(priv)
	acc := keyringAccount(profile, host, pending)
	fallbackPath, err := s.fallbackKeyPath(profile, host, pending)
	if err != nil {
		return err
	}
	// AQBOT_KEY_STORE=file is for hosts without a usable keyring (CI, containers).
	if fileKeyStore() {
		return WriteFileAtomic0600(fallbackPath, []byte(encoded+"\n"))
	}
	if kerr := keyring.Set(KeyringService, acc, encoded); kerr == nil {
		// Clean up any stale fallback file.
		_ = os.Remove(fallbackPath)
		return nil
	} else {
		if werr := WriteFileAtomic0600(fallbackPath, []byte(encoded+"\n")); werr != nil {
			return fmt.Errorf("钥匙串不可用且写入本地密钥文件失败: %w", werr)
		}
		if s.Stderr != nil {
			fmt.Fprintf(s.Stderr, "提示：系统钥匙串不可用，已将密钥安全保存到本地 0600 文件：%s\n", fallbackPath)
		}
		return nil
	}
}

// LoadKey retrieves the active Ed25519 private key from keyring or fallback file.
func (s *Store) LoadKey(profile, host string) (ed25519.PrivateKey, error) {
	return s.loadKeyInternal(profile, host, false)
}

func (s *Store) loadKeyInternal(profile, host string, pending bool) (ed25519.PrivateKey, error) {
	acc := keyringAccount(profile, host, pending)
	val, kerr := "", error(keyring.ErrNotFound)
	if !fileKeyStore() {
		val, kerr = keyring.Get(KeyringService, acc)
	}
	if kerr == nil && strings.TrimSpace(val) != "" {
		return DecodePrivateKey(val)
	}
	fallbackPath, err := s.fallbackKeyPath(profile, host, pending)
	if err != nil {
		return nil, err
	}
	raw, ferr := os.ReadFile(fallbackPath)
	if ferr == nil {
		return DecodePrivateKey(string(raw))
	}
	if errors.Is(kerr, keyring.ErrNotFound) || errors.Is(ferr, os.ErrNotExist) {
		return nil, os.ErrNotExist
	}
	return nil, errors.New("无法读取设备密钥")
}

// DeleteKey deletes the active key from both keyring and fallback file.
func (s *Store) DeleteKey(profile, host string) error {
	return s.deleteKeyInternal(profile, host, false)
}

func (s *Store) deleteKeyInternal(profile, host string, pending bool) error {
	acc := keyringAccount(profile, host, pending)
	if !fileKeyStore() {
		_ = keyring.Delete(KeyringService, acc)
	}
	fallbackPath, err := s.fallbackKeyPath(profile, host, pending)
	if err != nil {
		return err
	}
	if err := os.Remove(fallbackPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// SavePendingLogin saves pending two-step login metadata and its private key without
// affecting active credentials.
func (s *Store) SavePendingLogin(profile, host string, pending *PendingLogin, priv ed25519.PrivateKey) error {
	if err := s.saveKeyInternal(profile, host, priv, true); err != nil {
		return err
	}
	p, err := s.pendingProfilePath(profile)
	if err != nil {
		return err
	}
	raw, err := json.MarshalIndent(pending, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	return WriteFileAtomic0600(p, raw)
}

// LoadPendingLogin loads pending two-step login metadata and its private key.
func (s *Store) LoadPendingLogin(profile string) (*PendingLogin, ed25519.PrivateKey, string, error) {
	p, err := s.pendingProfilePath(profile)
	if err != nil {
		return nil, nil, "", err
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return nil, nil, "", err
	}
	var pl PendingLogin
	if err := json.Unmarshal(raw, &pl); err != nil {
		return nil, nil, "", fmt.Errorf("解析待完成登录状态失败: %w", err)
	}
	_, host, err := NormalizeBaseURL(pl.URL)
	if err != nil {
		return nil, nil, "", err
	}
	priv, err := s.loadKeyInternal(profile, host, true)
	if err != nil {
		return nil, nil, "", err
	}
	return &pl, priv, host, nil
}

// DeletePendingLogin removes pending login state and pending private key.
func (s *Store) DeletePendingLogin(profile, host string) error {
	if host != "" {
		_ = s.deleteKeyInternal(profile, host, true)
	}
	p, err := s.pendingProfilePath(profile)
	if err != nil {
		return err
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// DeleteCatalogCache removes the cached catalog file for profile + deviceID.
func (s *Store) DeleteCatalogCache(profile, deviceID string) {
	if deviceID == "" {
		return
	}
	if p, err := s.CatalogCachePath(profile, deviceID); err == nil {
		_ = os.Remove(p)
	}
}

// WriteFileAtomic0600 atomically writes data to path with 0600 file mode and 0700 parent dir.
func WriteFileAtomic0600(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	// Ensure permissions even on filesystems with quirks.
	_ = os.Chmod(path, 0o600)
	cleanup = false
	return nil
}
