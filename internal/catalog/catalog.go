package catalog

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/AstroQore/aqbot-cli/internal/auth"
)

// Catalog is the command directory served by POST /cli/v1/catalog.
type Catalog struct {
	ETag             string        `json:"etag"`
	MinClientVersion string        `json:"min_client_version,omitempty"`
	Commands         []CommandSpec `json:"commands"`
}

// CommandSpec describes a single server-declared CLI command.
type CommandSpec struct {
	Name         string          `json:"name"`
	Summary      string          `json:"summary,omitempty"`
	Description  string          `json:"description,omitempty"`
	Group        string          `json:"group,omitempty"` // "required" | "optional" | "none" | ""
	Write        bool            `json:"write,omitempty"`
	Irreversible bool            `json:"irreversible,omitempty"`
	Params       json.RawMessage `json:"params,omitempty"`
	CLI          *CLIHints       `json:"cli,omitempty"`
}

// CLIHints provides client-side argument & output hints for a command.
type CLIHints struct {
	Positionals []string   `json:"positionals,omitempty"`
	KV          string     `json:"kv,omitempty"`
	File        string     `json:"file,omitempty"`
	Secret      StringList `json:"secret,omitempty"`
	Generate    string     `json:"generate,omitempty"`
	Rows        string     `json:"rows,omitempty"`
	Columns     ColumnList `json:"columns,omitempty"`
}

// StringList unmarshals either a single JSON string or a JSON array of strings.
type StringList []string

func (s *StringList) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "null" {
		*s = nil
		return nil
	}
	if strings.HasPrefix(trimmed, "\"") {
		var single string
		if err := json.Unmarshal(data, &single); err != nil {
			return err
		}
		if single != "" {
			*s = []string{single}
		} else {
			*s = nil
		}
		return nil
	}
	var list []string
	if err := json.Unmarshal(data, &list); err != nil {
		return err
	}
	*s = list
	return nil
}

// ColumnSpec describes one column in table output.
type ColumnSpec struct {
	Key   string `json:"key"`
	Label string `json:"label,omitempty"`
}

// ColumnList unmarshals an array where elements are either strings ("id") or objects ({"key":"id","label":"ID"}).
type ColumnList []ColumnSpec

func (c *ColumnList) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "null" {
		*c = nil
		return nil
	}
	var rawItems []json.RawMessage
	if err := json.Unmarshal(data, &rawItems); err != nil {
		return err
	}
	out := make([]ColumnSpec, 0, len(rawItems))
	for _, item := range rawItems {
		it := strings.TrimSpace(string(item))
		if strings.HasPrefix(it, "\"") {
			var k string
			if err := json.Unmarshal(item, &k); err != nil {
				return err
			}
			out = append(out, ColumnSpec{Key: k, Label: k})
		} else {
			var col ColumnSpec
			if err := json.Unmarshal(item, &col); err != nil {
				return err
			}
			if col.Label == "" {
				col.Label = col.Key
			}
			out = append(out, col)
		}
	}
	*c = out
	return nil
}

type catalogWireResponse struct {
	ETag             string        `json:"etag"`
	Unchanged        bool          `json:"unchanged,omitempty"`
	MinClientVersion string        `json:"min_client_version,omitempty"`
	Commands         []CommandSpec `json:"commands,omitempty"`
}

// LoadCache loads a cached catalog from disk.
func LoadCache(path string) (*Catalog, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var cat Catalog
	if err := json.Unmarshal(raw, &cat); err != nil {
		return nil, err
	}
	return &cat, nil
}

// SaveCache writes the catalog to disk atomically with 0600 permissions.
func SaveCache(path string, cat *Catalog) error {
	raw, err := json.Marshal(cat)
	if err != nil {
		return err
	}
	return auth.WriteFileAtomic0600(path, raw)
}

// MergeResponse merges a /cli/v1/catalog response with an optional cached catalog.
// Returns the effective catalog and whether it changed (should be saved).
func MergeResponse(cached *Catalog, raw json.RawMessage) (*Catalog, bool, error) {
	var resp catalogWireResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, false, fmt.Errorf("解析命令目录失败: %w", err)
	}
	if resp.Unchanged {
		if cached == nil {
			return nil, false, fmt.Errorf("服务端返回目录未变，但本地无缓存")
		}
		if resp.ETag != "" {
			cached.ETag = resp.ETag
		}
		if resp.MinClientVersion != "" {
			cached.MinClientVersion = resp.MinClientVersion
		}
		return cached, false, nil
	}
	cat := &Catalog{
		ETag:             resp.ETag,
		MinClientVersion: resp.MinClientVersion,
		Commands:         resp.Commands,
	}
	return cat, true, nil
}

// Find finds a command by exact dot-separated name.
func (c *Catalog) Find(name string) *CommandSpec {
	if c == nil {
		return nil
	}
	for i := range c.Commands {
		if c.Commands[i].Name == name {
			return &c.Commands[i]
		}
	}
	return nil
}

// MatchCommand finds the command using longest prefix word matching
// (e.g. ["admin", "config", "set", ...] -> "admin.config.set").
// Also accepts an exact dot-separated command name in tokens[0].
func (c *Catalog) MatchCommand(tokens []string) (*CommandSpec, int) {
	if c == nil || len(tokens) == 0 {
		return nil, 0
	}
	// Collect leading command-word candidates (stop before flags, "--", or key=value tokens).
	maxWords := 0
	for _, tok := range tokens {
		if tok == "--" || strings.HasPrefix(tok, "-") || strings.Contains(tok, "=") {
			break
		}
		maxWords++
	}
	if maxWords == 0 {
		return nil, 0
	}

	index := make(map[string]*CommandSpec, len(c.Commands))
	for i := range c.Commands {
		index[c.Commands[i].Name] = &c.Commands[i]
	}

	for n := maxWords; n >= 1; n-- {
		candidate := strings.Join(tokens[:n], ".")
		if cmd, ok := index[candidate]; ok {
			return cmd, n
		}
	}
	return nil, 0
}

// OpsGetParamName returns the parameter name ops.get expects for an operation ID.
func (c *Catalog) OpsGetParamName() string {
	cmd := c.Find("ops.get")
	if cmd == nil {
		return "operation_id"
	}
	if cmd.CLI != nil && len(cmd.CLI.Positionals) > 0 {
		p := strings.TrimSuffix(cmd.CLI.Positionals[0], "...")
		if p != "" {
			return p
		}
	}
	root, err := parseRootSchema(cmd.Params)
	if err == nil && root != nil {
		if _, ok := root.Properties["operation_id"]; ok {
			return "operation_id"
		}
		if _, ok := root.Properties["id"]; ok {
			return "id"
		}
		for k := range root.Properties {
			return k
		}
	}
	return "operation_id"
}

// GeneratedAPIKey holds the locally generated group API key and its server-side metadata.
type GeneratedAPIKey struct {
	Token     string
	KeyID     string
	TokenHash string
	TokenHint string
}

// GenerateAPIKey generates a group API key matching MiniApp's exact format:
//   - token = "aqk_" + base64url(32 random bytes, no padding)
//   - key_id = "group_" + base36(unix_ms) + "_" + base64url(6 random bytes, no padding)
//   - token_hash = hex(SHA256(token))
//   - token_hint = token[:9] + "…" + token[len(token)-4:]
func GenerateAPIKey(now time.Time) (*GeneratedAPIKey, error) {
	tokenRand := make([]byte, 32)
	if _, err := rand.Read(tokenRand); err != nil {
		return nil, fmt.Errorf("生成 API key 随机字节失败: %w", err)
	}
	idRand := make([]byte, 6)
	if _, err := rand.Read(idRand); err != nil {
		return nil, fmt.Errorf("生成 key_id 随机字节失败: %w", err)
	}
	token := "aqk_" + auth.EncodeBase64URL(tokenRand)
	keyID := "group_" + strconv.FormatInt(now.UnixMilli(), 36) + "_" + auth.EncodeBase64URL(idRand)
	sum := sha256.Sum256([]byte(token))
	tokenHash := hex.EncodeToString(sum[:])
	tokenHint := token[:9] + "…" + token[len(token)-4:]
	return &GeneratedAPIKey{
		Token:     token,
		KeyID:     keyID,
		TokenHash: tokenHash,
		TokenHint: tokenHint,
	}, nil
}

// CompareSemver compares two dotted numeric versions (optional leading "v").
// Returns -1 if a < b, 0 if equal, 1 if a > b.
func CompareSemver(a, b string) int {
	pa := parseSemverParts(a)
	pb := parseSemverParts(b)
	maxLen := len(pa)
	if len(pb) > maxLen {
		maxLen = len(pb)
	}
	for i := 0; i < maxLen; i++ {
		va, vb := 0, 0
		if i < len(pa) {
			va = pa[i]
		}
		if i < len(pb) {
			vb = pb[i]
		}
		if va < vb {
			return -1
		}
		if va > vb {
			return 1
		}
	}
	return 0
}

func parseSemverParts(v string) []int {
	v = strings.TrimSpace(strings.TrimPrefix(v, "v"))
	if idx := strings.IndexAny(v, "-+"); idx >= 0 {
		v = v[:idx]
	}
	if v == "" {
		return nil
	}
	parts := strings.Split(v, ".")
	out := make([]int, 0, len(parts))
	for _, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil {
			return nil
		}
		out = append(out, n)
	}
	return out
}
