package catalog

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestMatchCommandLongestPrefix(t *testing.T) {
	cat := &Catalog{
		Commands: []CommandSpec{
			{Name: "admin.config"},
			{Name: "admin.config.set"},
			{Name: "config.set"},
			{Name: "groups.list"},
		},
	}

	cmd, n := cat.MatchCommand([]string{"admin", "config", "set", "foo=bar"})
	if cmd == nil || cmd.Name != "admin.config.set" || n != 3 {
		t.Fatalf("got (%v, %d), want (admin.config.set, 3)", cmd, n)
	}

	cmd, n = cat.MatchCommand([]string{"admin.config.set", "foo=bar"})
	if cmd == nil || cmd.Name != "admin.config.set" || n != 1 {
		t.Fatalf("dot match got (%v, %d), want (admin.config.set, 1)", cmd, n)
	}

	cmd, n = cat.MatchCommand([]string{"groups", "list", "--all"})
	if cmd == nil || cmd.Name != "groups.list" || n != 2 {
		t.Fatalf("got (%v, %d), want (groups.list, 2)", cmd, n)
	}
}

func TestParseCommandArgsComprehensive(t *testing.T) {
	t.Run("kv and negative group id", func(t *testing.T) {
		cmd := &CommandSpec{
			Name:  "config.set",
			Group: "required",
			Write: true,
			Params: json.RawMessage(`{
				"type": "object",
				"properties": {
					"values": {"type": "object"}
				},
				"required": ["values"]
			}`),
			CLI: &CLIHints{KV: "values"},
		}
		gid := int64(-1001234567890)
		parsed, err := ParseCommandArgs(cmd, []string{
			"points_name=金币",
			"daily_limit=100",
			"enabled=true",
			"tags=[\"vip\",\"pro\"]",
			"neg=-42",
		}, nil, &gid)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		vals := parsed.Params["values"].(map[string]any)
		if vals["points_name"] != "金币" {
			t.Fatalf("points_name = %#v", vals["points_name"])
		}
		if vals["daily_limit"] != int64(100) {
			t.Fatalf("daily_limit = %#v", vals["daily_limit"])
		}
		if vals["enabled"] != true {
			t.Fatalf("enabled = %#v", vals["enabled"])
		}
		if vals["neg"] != int64(-42) {
			t.Fatalf("neg = %#v", vals["neg"])
		}
		if !reflect.DeepEqual(vals["tags"], []any{"vip", "pro"}) {
			t.Fatalf("tags = %#v", vals["tags"])
		}
	})

	t.Run("arrays booleans negative ints $defs/$ref anyOf/null", func(t *testing.T) {
		cmd := &CommandSpec{
			Name:  "members.adjust",
			Group: "required",
			Write: true,
			Params: json.RawMessage(`{
				"$defs": {
					"ModeEnum": {"type": "string", "enum": ["add", "set"]},
					"FilterObj": {"type": "object", "properties": {"active": {"type": "boolean"}}}
				},
				"type": "object",
				"properties": {
					"user_id": {"type": "integer"},
					"delta": {"anyOf": [{"type": "integer"}, {"type": "null"}]},
					"all": {"anyOf": [{"type": "boolean"}, {"type": "null"}]},
					"tags": {"type": "array", "items": {"type": "string"}},
					"ids": {"type": "array", "items": {"type": "integer"}},
					"mode": {"$ref": "#/$defs/ModeEnum"},
					"filter": {"anyOf": [{"$ref": "#/$defs/FilterObj"}, {"type": "null"}]}
				},
				"required": ["user_id", "mode"]
			}`),
		}
		gid := int64(-1001234567890)
		filterPath := filepath.Join(t.TempDir(), "filter.json")
		if err := os.WriteFile(filterPath, []byte(`{"active":true}`), 0o600); err != nil {
			t.Fatal(err)
		}
		parsed, err := ParseCommandArgs(cmd, []string{
			"--user-id", "123456",
			"--delta", "-50",
			"--all",
			"--tags", "a,b",
			"--tags", "c",
			"--ids=1,2",
			"--ids", "-3",
			"--mode", "add",
			"--filter", "@" + filterPath,
		}, nil, &gid)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if parsed.Params["user_id"] != int64(123456) {
			t.Fatalf("user_id = %#v", parsed.Params["user_id"])
		}
		if parsed.Params["delta"] != int64(-50) {
			t.Fatalf("delta = %#v", parsed.Params["delta"])
		}
		if parsed.Params["all"] != true {
			t.Fatalf("all = %#v", parsed.Params["all"])
		}
		if !reflect.DeepEqual(parsed.Params["tags"], []any{"a", "b", "c"}) {
			t.Fatalf("tags = %#v", parsed.Params["tags"])
		}
		if !reflect.DeepEqual(parsed.Params["ids"], []any{int64(1), int64(2), int64(-3)}) {
			t.Fatalf("ids = %#v", parsed.Params["ids"])
		}
		if parsed.Params["mode"] != "add" {
			t.Fatalf("mode = %#v", parsed.Params["mode"])
		}
		if !reflect.DeepEqual(parsed.Params["filter"], map[string]any{"active": true}) {
			t.Fatalf("filter = %#v", parsed.Params["filter"])
		}

		// Bool explicit false
		parsed2, err := ParseCommandArgs(cmd, []string{"--user-id", "1", "--mode", "set", "--all=false"}, nil, &gid)
		if err != nil || parsed2.Params["all"] != false {
			t.Fatalf("expected all=false, got %#v, err=%v", parsed2, err)
		}

		// Invalid enum
		if _, err := ParseCommandArgs(cmd, []string{"--user-id", "1", "--mode", "invalid"}, nil, &gid); err == nil {
			t.Fatalf("expected error for invalid enum")
		}
	})

	t.Run("secret rejects direct flag and reads file or stdin", func(t *testing.T) {
		cmd := &CommandSpec{
			Name:  "shop.deliver",
			Group: "required",
			Write: true,
			Params: json.RawMessage(`{
				"type": "object",
				"properties": {
					"token": {"type": "string"},
					"codes": {"anyOf": [{"type": "array", "items": {"type": "string"}}, {"type": "null"}]}
				},
				"required": ["token"]
			}`),
			CLI: &CLIHints{Secret: StringList{"token", "codes"}},
		}
		gid := int64(-100999)

		// Direct secret flag must be rejected.
		_, err := ParseCommandArgs(cmd, []string{"--token", "supersecret"}, nil, &gid)
		if err == nil || !strings.Contains(err.Error(), "--token-file") {
			t.Fatalf("expected secret rejection pointing to --token-file, got: %v", err)
		}

		// Read single secret from file (trim trailing newline) and array secret from stdin.
		tokFile := filepath.Join(t.TempDir(), "tok.txt")
		if err := os.WriteFile(tokFile, []byte("secret-value-1\r\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		parsed, err := ParseCommandArgs(cmd, []string{
			"--token-file", tokFile,
			"--codes-file", "-",
		}, strings.NewReader("CDK-1\nCDK-2\r\n\nCDK-3\n"), &gid)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if parsed.Params["token"] != "secret-value-1" {
			t.Fatalf("token = %q", parsed.Params["token"])
		}
		if !reflect.DeepEqual(parsed.Params["codes"], []any{"CDK-1", "CDK-2", "CDK-3"}) {
			t.Fatalf("codes = %#v", parsed.Params["codes"])
		}
	})

	t.Run("positionals variadic and file hint", func(t *testing.T) {
		cmd := &CommandSpec{
			Name:  "activity.create",
			Group: "required",
			Write: true,
			Params: json.RawMessage(`{
				"type": "object",
				"properties": {
					"kind": {"type": "string"},
					"tags": {"type": "array", "items": {"type": "string"}},
					"payload": {"type": "object"}
				},
				"required": ["kind", "payload"]
			}`),
			CLI: &CLIHints{
				Positionals: []string{"kind", "tags..."},
				File:        "payload",
			},
		}
		gid := int64(-1001)
		parsed, err := ParseCommandArgs(cmd, []string{"lottery", "hot", "vip", "--file", "-"}, strings.NewReader(`{"title":"抽奖"}`), &gid)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if parsed.Params["kind"] != "lottery" {
			t.Fatalf("kind = %#v", parsed.Params["kind"])
		}
		if !reflect.DeepEqual(parsed.Params["tags"], []any{"hot", "vip"}) {
			t.Fatalf("tags = %#v", parsed.Params["tags"])
		}
		if !reflect.DeepEqual(parsed.Params["payload"], map[string]any{"title": "抽奖"}) {
			t.Fatalf("payload = %#v", parsed.Params["payload"])
		}
	})

	t.Run("unknown flag missing required missing group missing out", func(t *testing.T) {
		cmd := &CommandSpec{
			Name:  "api-keys.create",
			Group: "required",
			Write: true,
			Params: json.RawMessage(`{
				"type": "object",
				"properties": {
					"name": {"type": "string"},
					"key_id": {"type": "string"},
					"token_hash": {"type": "string"},
					"token_hint": {"type": "string"}
				},
				"required": ["name", "key_id", "token_hash", "token_hint"]
			}`),
			CLI: &CLIHints{Generate: "api_key"},
		}
		// Missing group
		if _, err := ParseCommandArgs(cmd, []string{"--name", "k1", "--out", "/tmp/x"}, nil, nil); err == nil {
			t.Fatalf("expected error for missing group")
		}
		gid := int64(-1001)
		// Missing --out
		if _, err := ParseCommandArgs(cmd, []string{"--name", "k1"}, nil, &gid); err == nil {
			t.Fatalf("expected error for missing --out")
		}
		// Missing required --name
		if _, err := ParseCommandArgs(cmd, []string{"--out", "/tmp/x"}, nil, &gid); err == nil {
			t.Fatalf("expected error for missing --name")
		}
		// Unknown flag
		if _, err := ParseCommandArgs(cmd, []string{"--name", "k1", "--out", "/tmp/x", "--bogus", "1"}, nil, &gid); err == nil {
			t.Fatalf("expected error for unknown flag")
		}
		// Valid: auto-generated key_id/token_hash/token_hint do not block required validation.
		parsed, err := ParseCommandArgs(cmd, []string{"--name", "k1", "--out", "/tmp/x"}, nil, &gid)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if parsed.OutPath != "/tmp/x" || parsed.Params["name"] != "k1" {
			t.Fatalf("unexpected parsed result: %#v", parsed)
		}
	})
}

func TestGenerateAPIKeyFormat(t *testing.T) {
	now := time.UnixMilli(1765123200123)
	k, err := GenerateAPIKey(now)
	if err != nil {
		t.Fatalf("GenerateAPIKey: %v", err)
	}
	if !strings.HasPrefix(k.Token, "aqk_") || len(k.Token) != 4+43 {
		t.Fatalf("unexpected token format/len: %q (len=%d)", k.Token, len(k.Token))
	}
	if strings.Contains(k.Token, "=") {
		t.Fatalf("token must not have base64 padding: %q", k.Token)
	}
	if !strings.HasPrefix(k.KeyID, "group_") {
		t.Fatalf("unexpected key_id format: %q", k.KeyID)
	}
	parts := strings.SplitN(k.KeyID, "_", 3)
	if len(parts) != 3 || parts[1] == "" || len(parts[2]) != 8 {
		t.Fatalf("expected group_<base36ms>_<8-char base64url>, got %q", k.KeyID)
	}
	sum := sha256.Sum256([]byte(k.Token))
	if k.TokenHash != hex.EncodeToString(sum[:]) {
		t.Fatalf("token_hash mismatch")
	}
	wantHint := k.Token[:9] + "…" + k.Token[len(k.Token)-4:]
	if k.TokenHint != wantHint {
		t.Fatalf("token_hint = %q, want %q", k.TokenHint, wantHint)
	}
}

func TestSecretObjectIsSentAsAnObject(t *testing.T) {
	cmd := &CommandSpec{
		Name: "activity.create", Group: "none", Write: true,
		Params: json.RawMessage(`{"type":"object","properties":{"document":{"type":"object"}},"required":["document"]}`),
		CLI:    &CLIHints{File: "document", Secret: []string{"document"}},
	}
	for _, flag := range []string{"--document-file", "--file"} {
		parsed, err := ParseCommandArgs(cmd, []string{flag, "-"}, strings.NewReader(`{"name":"活动"}`), nil)
		if err != nil {
			t.Fatalf("%s: %v", flag, err)
		}
		if doc, ok := parsed.Params["document"].(map[string]any); !ok || doc["name"] != "活动" {
			t.Fatalf("%s: document = %#v", flag, parsed.Params["document"])
		}
	}
	if _, err := ParseCommandArgs(cmd, []string{"--document-file", "-"}, strings.NewReader(`[1]`), nil); err == nil {
		t.Fatal("a document that is not an object must be refused")
	}
}

func TestUsageNamesPositionalsAndDescribesParameters(t *testing.T) {
	cmd := &CommandSpec{
		Name: "activity.deliver", Summary: "发放单项奖励", Group: "required", Write: true,
		Params: json.RawMessage(`{"type":"object","required":["kind","index"],"properties":{
			"kind":{"type":"string","description":"活动类型"},
			"index":{"type":"integer","description":"奖项序号，从 1 开始"},
			"cdk":{"type":"string","description":"兑换码"}}}`),
		CLI: &CLIHints{Positionals: []string{"kind", "index"}, Secret: []string{"cdk"}},
	}
	usage := FormatUsage(cmd)
	for _, want := range []string{"<kind>", "<index>", "位置参数", "奖项序号，从 1 开始", "--cdk-file <路径|->"} {
		if !strings.Contains(usage, want) {
			t.Fatalf("usage lacks %q:\n%s", want, usage)
		}
	}
	if strings.Contains(usage, "--index") || strings.Index(usage, "<kind>  ") > strings.Index(usage, "--cdk-file") {
		t.Fatalf("positionals must be listed first and not as flags:\n%s", usage)
	}
}

func TestGroupUsageListsTheCommandsUnderOneWord(t *testing.T) {
	cat := &Catalog{Commands: []CommandSpec{
		{Name: "guard.list", Summary: "查看签到守卫名单"},
		{Name: "guard.cmd-whitelist-clear", Summary: "清空白名单", Write: true, Irreversible: true},
		{Name: "guardian.x", Summary: "别的组"},
	}}
	usage := FormatGroupUsage(cat, "guard")
	if !strings.Contains(usage, "guard list") || !strings.Contains(usage, "[写，不可逆]") || strings.Contains(usage, "guardian") {
		t.Fatalf("unexpected group usage:\n%s", usage)
	}
	if FormatGroupUsage(cat, "nosuch") != "" {
		t.Fatal("an unknown group has no usage")
	}
}
