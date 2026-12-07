package app

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AstroQore/aqbot-cli/internal/api"
	"github.com/AstroQore/aqbot-cli/internal/auth"
	"github.com/AstroQore/aqbot-cli/internal/catalog"
	"github.com/zalando/go-keyring"
)

type fakePending struct {
	pub      ed25519.PublicKey
	code     string
	approved bool
	pairing  string
	devName  string
}

type fakeOp struct {
	id         string
	label      string
	pollsLeft  int
	finalState string
	errCode    string
	errDetail  string
	result     any
	lastGroup  *int64
}

type fakeServer struct {
	mu                sync.Mutex
	server            *httptest.Server
	pending           map[string]*fakePending
	devices           map[string]ed25519.PublicKey
	revoked           map[string]bool
	usedNonces        map[string]bool
	catalogETag       string
	catalogCalls      int
	ops               map[string]*fakeOp
	tamperPairing     bool
	badLoginLink      bool
	writeDropCount    int
	writeAttempts     int
	writeSeenReqIDs   []string
	nextWriteMode     string // "done", "ops_ok", "ops_partial", "ops_fail", "ops_timeout", "error_503", "error_403", "api_key_fail"
	lastImageCT       string
	lastImageLen      int
	lastConfigParams  map[string]any
	lastConfigGroupID *int64
	lastConfigDryRun  bool
}

func newFakeServer(t *testing.T) *fakeServer {
	t.Helper()
	fs := &fakeServer{
		pending:       map[string]*fakePending{},
		devices:       map[string]ed25519.PublicKey{},
		revoked:       map[string]bool{},
		usedNonces:    map[string]bool{},
		catalogETag:   "etag-v1",
		ops:           map[string]*fakeOp{},
		nextWriteMode: "done",
	}
	fs.server = httptest.NewServer(http.HandlerFunc(fs.handle))
	t.Cleanup(fs.server.Close)
	return fs
}

func (f *fakeServer) handle(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, 405, "method_not_allowed", "only POST", "")
		return
	}
	if r.URL.RawQuery != "" {
		writeErr(w, 400, "invalid_params", "query params forbidden", "")
		return
	}
	rawBody, _ := io.ReadAll(r.Body)

	switch r.URL.Path {
	case "/cli/v1/login/start":
		f.handleLoginStart(w, rawBody)
		return
	case "/cli/v1/login/complete":
		f.handleLoginComplete(w, r, rawBody)
		return
	}

	devID, ok := f.verifyDeviceSig(w, r, rawBody)
	if !ok {
		return
	}

	switch r.URL.Path {
	case "/cli/v1/whoami":
		writeOK(w, map[string]any{
			"user": map[string]any{
				"id":                10001,
				"name":              "AQ",
				"is_super_admin":    true,
				"can_view_identity": true,
			},
			"device": map[string]any{
				"id":         devID,
				"name":       "test-mac",
				"mode":       "rw",
				"expires_at": "2027-03-01T00:00:00Z",
			},
		}, "req-whoami")
	case "/cli/v1/logout":
		f.mu.Lock()
		f.revoked[devID] = true
		f.mu.Unlock()
		writeOK(w, map[string]any{}, "req-logout")
	case "/cli/v1/catalog":
		f.handleCatalog(w, rawBody)
	case "/cli/v1/images":
		f.mu.Lock()
		f.lastImageCT = r.Header.Get("Content-Type")
		f.lastImageLen = len(rawBody)
		f.mu.Unlock()
		writeOK(w, map[string]any{
			"asset": map[string]any{
				"id":           "img_001",
				"content_type": r.Header.Get("Content-Type"),
				"size":         len(rawBody),
			},
		}, "req-img")
	default:
		if strings.HasPrefix(r.URL.Path, "/cli/v1/commands/") {
			cmdName := strings.TrimPrefix(r.URL.Path, "/cli/v1/commands/")
			f.handleCommand(w, cmdName, rawBody)
			return
		}
		writeErr(w, 404, "unknown_command", "not found", "")
	}
}

func (f *fakeServer) handleLoginStart(w http.ResponseWriter, rawBody []byte) {
	var req api.LoginStartRequest
	if err := json.Unmarshal(rawBody, &req); err != nil {
		writeErr(w, 400, "invalid_params", err.Error(), "")
		return
	}
	pubRaw, err := auth.DecodeBase64URL(req.PublicKey)
	if err != nil || len(pubRaw) != ed25519.PublicKeySize {
		writeErr(w, 400, "invalid_params", "bad public_key", "")
		return
	}
	f.mu.Lock()
	reqID := fmt.Sprintf("loginreq_%d", len(f.pending)+1)
	pairing := auth.PairingCode(pubRaw, reqID)
	if f.tamperPairing {
		pairing = "deadbeef"
	}
	link := "https://t.me/aq_test_bot?startapp=cli_" + reqID
	if f.badLoginLink {
		link = "https://evil.example.com/phish"
	}
	f.pending[reqID] = &fakePending{
		pub:      ed25519.PublicKey(pubRaw),
		code:     "654321",
		approved: false,
		pairing:  pairing,
		devName:  req.DeviceName,
	}
	f.mu.Unlock()

	writeOK(w, map[string]any{
		"request_id": reqID,
		"link":       link,
		"pairing":    pairing,
		"expires_in": 600,
	}, "srv-"+reqID)
}

func (f *fakeServer) handleLoginComplete(w http.ResponseWriter, r *http.Request, rawBody []byte) {
	var req api.LoginCompleteRequest
	if err := json.Unmarshal(rawBody, &req); err != nil {
		writeErr(w, 400, "invalid_params", err.Error(), "")
		return
	}
	f.mu.Lock()
	p, ok := f.pending[req.RequestID]
	f.mu.Unlock()
	if !ok {
		writeErr(w, 400, "login_expired", "登录已过期", "srv-lc")
		return
	}
	if !f.verifySigWithKey(w, r, rawBody, req.RequestID, p.pub) {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if !p.approved {
		// Approve automatically after first pending attempt to test interactive retry!
		p.approved = true
		writeErr(w, 409, "authorization_pending", "请先在 Telegram 批准", "srv-lc")
		return
	}
	if req.Code != p.code {
		writeErr(w, 400, "invalid_code", "确认码不正确", "srv-lc")
		return
	}
	devID := fmt.Sprintf("dev-%d", len(f.devices)+1)
	f.devices[devID] = p.pub
	delete(f.pending, req.RequestID)
	writeOK(w, map[string]any{
		"device_id": devID,
		"user": map[string]any{
			"id":   10001,
			"name": "AQ",
		},
		"mode":       "rw",
		"expires_at": "2027-03-01T00:00:00Z",
	}, "srv-lc-ok")
}

func (f *fakeServer) verifyDeviceSig(w http.ResponseWriter, r *http.Request, rawBody []byte) (string, bool) {
	devID := r.Header.Get("X-AQ-Device")
	f.mu.Lock()
	pub, ok := f.devices[devID]
	revoked := f.revoked[devID]
	f.mu.Unlock()
	if !ok {
		writeErr(w, 401, "unauthenticated", "未知设备", "")
		return "", false
	}
	if revoked {
		writeErr(w, 401, "device_revoked", "设备已撤销", "")
		return "", false
	}
	if !f.verifySigWithKey(w, r, rawBody, devID, pub) {
		return "", false
	}
	return devID, true
}

func (f *fakeServer) verifySigWithKey(w http.ResponseWriter, r *http.Request, rawBody []byte, wantDevice string, pub ed25519.PublicKey) bool {
	dev := r.Header.Get("X-AQ-Device")
	tsStr := r.Header.Get("X-AQ-Time")
	nonce := r.Header.Get("X-AQ-Nonce")
	sig := r.Header.Get("X-AQ-Sign")
	if dev != wantDevice || tsStr == "" || nonce == "" || sig == "" {
		writeErr(w, 401, "unauthenticated", "缺少签名头", "")
		return false
	}
	ts, err := strconv.ParseInt(tsStr, 10, 64)
	if err != nil {
		writeErr(w, 401, "unauthenticated", "时间格式错误", "")
		return false
	}
	if !auth.VerifySignature(pub, r.Method, r.URL.Path, rawBody, ts, nonce, dev, sig) {
		writeErr(w, 401, "unauthenticated", "签名验证失败", "")
		return false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.usedNonces[nonce] {
		writeErr(w, 401, "unauthenticated", "nonce 重放", "")
		return false
	}
	f.usedNonces[nonce] = true
	return true
}

func (f *fakeServer) handleCatalog(w http.ResponseWriter, rawBody []byte) {
	var req struct {
		ETag string `json:"etag"`
	}
	_ = json.Unmarshal(rawBody, &req)
	f.mu.Lock()
	f.catalogCalls++
	etag := f.catalogETag
	f.mu.Unlock()

	if req.ETag != "" && req.ETag == etag {
		writeOK(w, map[string]any{
			"etag":      etag,
			"unchanged": true,
		}, "req-cat")
		return
	}

	writeOK(w, catalog.Catalog{
		ETag:             etag,
		MinClientVersion: "0.1.0",
		Commands: []catalog.CommandSpec{
			{
				Name:    "groups.list",
				Summary: "列出管理的群",
				Group:   "none",
				Write:   false,
				Params:  json.RawMessage(`{"type":"object","properties":{"all":{"type":"boolean"}}}`),
				CLI: &catalog.CLIHints{
					Rows: "groups",
					Columns: catalog.ColumnList{
						{Key: "id", Label: "ID"},
						{Key: "title", Label: "群名"},
					},
				},
			},
			{
				Name:         "config.set",
				Summary:      "修改群配置",
				Group:        "required",
				Write:        true,
				Irreversible: false,
				Params:       json.RawMessage(`{"type":"object","properties":{"values":{"type":"object"}},"required":["values"]}`),
				CLI:          &catalog.CLIHints{KV: "values"},
			},
			{
				Name:         "api-keys.create",
				Summary:      "创建群 API key",
				Group:        "required",
				Write:        true,
				Irreversible: false,
				Params: json.RawMessage(`{
					"type":"object",
					"properties":{
						"name":{"type":"string"},
						"key_id":{"type":"string"},
						"token_hash":{"type":"string"},
						"token_hint":{"type":"string"}
					},
					"required":["name","key_id","token_hash","token_hint"]
				}`),
				CLI: &catalog.CLIHints{Generate: "api_key"},
			},
			{
				Name:    "ops.get",
				Summary: "查询操作状态",
				Group:   "optional",
				Write:   false,
				Params:  json.RawMessage(`{"type":"object","properties":{"operation_id":{"type":"string"}},"required":["operation_id"]}`),
				CLI:     &catalog.CLIHints{Positionals: []string{"operation_id"}},
			},
		},
	}, "req-cat")
}

func (f *fakeServer) handleCommand(w http.ResponseWriter, name string, rawBody []byte) {
	var req api.CommandRequest
	if err := json.Unmarshal(rawBody, &req); err != nil {
		writeErr(w, 400, "invalid_params", err.Error(), "")
		return
	}

	switch name {
	case "groups.list":
		writeOK(w, map[string]any{
			"groups": []map[string]any{
				{"id": -1001234567890, "title": "\x1b[31m测试群<A>&B\x1b[0m"},
				{"id": -1009876543210, "title": "English Group"},
			},
		}, "req-groups")
	case "ops.get":
		opID, _ := req.Params["operation_id"].(string)
		f.mu.Lock()
		op, ok := f.ops[opID]
		if !ok {
			f.mu.Unlock()
			writeErr(w, 404, "not_found", "操作不存在", "req-op")
			return
		}
		op.lastGroup = req.GroupID
		state := "running"
		if op.pollsLeft > 0 {
			op.pollsLeft--
		} else {
			state = op.finalState
		}
		resp := map[string]any{
			"id":           op.id,
			"state":        state,
			"result":       op.result,
			"error_code":   op.errCode,
			"error_detail": op.errDetail,
		}
		f.mu.Unlock()
		writeOK(w, resp, "req-op")
	case "config.set", "api-keys.create":
		f.mu.Lock()
		f.lastConfigParams = req.Params
		f.lastConfigGroupID = req.GroupID
		f.lastConfigDryRun = req.DryRun
		mode := f.nextWriteMode
		if !req.DryRun {
			f.writeAttempts++
			f.writeSeenReqIDs = append(f.writeSeenReqIDs, req.RequestID)
			if f.writeDropCount > 0 {
				f.writeDropCount--
				f.mu.Unlock()
				if hj, ok := w.(http.Hijacker); ok {
					if conn, _, err := hj.Hijack(); err == nil {
						_ = conn.Close()
						return
					}
				}
				return
			}
		}
		f.mu.Unlock()

		if req.DryRun {
			writeOK(w, map[string]any{
				"dry_run":      true,
				"command":      name,
				"group":        map[string]any{"id": req.GroupID, "title": "测试群"},
				"params":       req.Params,
				"irreversible": false,
			}, req.RequestID)
			return
		}

		switch mode {
		case "error_503":
			writeErr(w, 503, "unavailable", "后端维护中", req.RequestID)
		case "error_403":
			writeErr(w, 403, "forbidden", "权限不足", req.RequestID)
		case "api_key_fail":
			writeErr(w, 400, "invalid_params", "重复名称", req.RequestID)
		case "ops_ok":
			f.mu.Lock()
			f.ops["op-1"] = &fakeOp{id: "op-1", label: "points_name", pollsLeft: 1, finalState: "succeeded", result: map[string]any{"ok": true}}
			f.mu.Unlock()
			writeOK(w, map[string]any{
				"operations": []map[string]any{
					{"label": "points_name", "operation_id": "op-1", "state": "queued"},
				},
			}, req.RequestID)
		case "ops_partial":
			f.mu.Lock()
			f.ops["op-p1"] = &fakeOp{id: "op-p1", label: "k1", pollsLeft: 0, finalState: "succeeded"}
			f.ops["op-p2"] = &fakeOp{id: "op-p2", label: "k2", pollsLeft: 0, finalState: "failed", errCode: "invalid_value", errDetail: "数值超限"}
			f.mu.Unlock()
			writeOK(w, map[string]any{
				"operations": []map[string]any{
					{"label": "k1", "operation_id": "op-p1", "state": "queued"},
					{"label": "k2", "operation_id": "op-p2", "state": "queued"},
				},
			}, req.RequestID)
		case "ops_fail":
			f.mu.Lock()
			f.ops["op-f1"] = &fakeOp{id: "op-f1", label: "k1", pollsLeft: 0, finalState: "cancelled", errCode: "cancelled", errDetail: "已取消"}
			f.mu.Unlock()
			writeOK(w, map[string]any{
				"operations": []map[string]any{
					{"label": "k1", "operation_id": "op-f1", "state": "queued"},
				},
			}, req.RequestID)
		case "ops_timeout":
			f.mu.Lock()
			f.ops["op-t1"] = &fakeOp{id: "op-t1", label: "k1", pollsLeft: 999, finalState: "running"}
			f.mu.Unlock()
			writeOK(w, map[string]any{
				"operations": []map[string]any{
					{"label": "k1", "operation_id": "op-t1", "state": "queued"},
				},
			}, req.RequestID)
		default:
			writeOK(w, map[string]any{"done": true}, req.RequestID)
		}
	default:
		writeErr(w, 404, "unknown_command", "未知命令", req.RequestID)
	}
}

func writeOK(w http.ResponseWriter, data any, reqID string) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok":         true,
		"data":       data,
		"request_id": reqID,
	})
}

func writeErr(w http.ResponseWriter, status int, code, msg, reqID string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok": false,
		"error": map[string]any{
			"code":    code,
			"message": msg,
		},
		"request_id": reqID,
	})
}

func newTestApp(t *testing.T, baseURL string, stdin string) (*App, *bytes.Buffer, *bytes.Buffer, *[]string) {
	t.Helper()
	cfgDir := t.TempDir()
	cacheDir := t.TempDir()
	var stdout, stderr bytes.Buffer
	var opened []string
	a := &App{
		Version: "0.2.0",
		Stdin:   strings.NewReader(stdin),
		Stdout:  &stdout,
		Stderr:  &stderr,
		Getenv: func(k string) string {
			if k == "AQBOT_URL" {
				return baseURL
			}
			return ""
		},
		Store: auth.NewStore(cfgDir, cacheDir, &stderr),
		OpenBrowser: func(link string) error {
			opened = append(opened, link)
			return nil
		},
		Now:         time.Now,
		Sleep:       func(ctx context.Context, d time.Duration) error { return ctx.Err() },
		PollInitial: 1 * time.Millisecond,
		PollMax:     5 * time.Millisecond,
	}
	return a, &stdout, &stderr, &opened
}

func runCLI(a *App, stdout, stderr *bytes.Buffer, stdin string, args ...string) int {
	stdout.Reset()
	stderr.Reset()
	a.Stdin = strings.NewReader(stdin)
	return a.Run(context.Background(), args)
}

func TestEndToEndLoginReadPreviewWritePollErrorsAndExitCodes(t *testing.T) {
	keyring.MockInit()
	fs := newFakeServer(t)
	a, stdout, stderr, opened := newTestApp(t, fs.server.URL, "")

	// 1. Local commands work before login.
	if code := runCLI(a, stdout, stderr, "", "version"); code != ExitOK || !strings.Contains(stdout.String(), `"version":"0.2.0"`) {
		t.Fatalf("version failed: code=%d out=%s", code, stdout.String())
	}
	if code := runCLI(a, stdout, stderr, "", "skills", "list"); code != ExitOK || !strings.Contains(stdout.String(), `"aqbot-cli"`) {
		t.Fatalf("skills list failed: code=%d out=%s", code, stdout.String())
	}
	if code := runCLI(a, stdout, stderr, "", "skills", "read"); code != ExitOK || !strings.Contains(stdout.String(), `aqbot-cli`) {
		t.Fatalf("skills read failed: code=%d out=%s", code, stdout.String())
	}
	if code := runCLI(a, stdout, stderr, "", "whoami"); code != ExitRejected {
		t.Fatalf("whoami before login: got exit %d, want 4", code)
	}

	// 2. Interactive login: first attempt returns authorization_pending, second succeeds.
	if code := runCLI(a, stdout, stderr, "654321\n654321\n", "login", "--name", "my-mbp"); code != ExitOK {
		t.Fatalf("interactive login failed: code=%d out=%s err=%s", code, stdout.String(), stderr.String())
	}
	if len(*opened) != 1 || !strings.HasPrefix((*opened)[0], "https://t.me/") {
		t.Fatalf("expected https://t.me/ link to be opened, got %#v", *opened)
	}
	if !strings.Contains(stderr.String(), "配对码") || !strings.Contains(stderr.String(), "尚未在 Telegram 批准") {
		t.Fatalf("expected pairing and authorization_pending guidance on stderr, got: %s", stderr.String())
	}

	// Verify profile saved with 0600 permissions.
	origProfile, err := a.Store.LoadProfile("default")
	if err != nil || origProfile.DeviceID != "dev-1" {
		t.Fatalf("expected saved device dev-1, got %#v err=%v", origProfile, err)
	}

	// 3. Failed re-login (pairing mismatch & bad code) MUST preserve old credentials!
	fs.mu.Lock()
	fs.tamperPairing = true
	fs.mu.Unlock()
	if code := runCLI(a, stdout, stderr, "", "login", "--no-open"); code != ExitRejected || !strings.Contains(stdout.String(), `"pairing_mismatch"`) {
		t.Fatalf("expected pairing mismatch exit 4, got code=%d out=%s", code, stdout.String())
	}
	fs.mu.Lock()
	fs.tamperPairing = false
	fs.badLoginLink = true
	fs.mu.Unlock()

	// Bad link must NOT be opened.
	*opened = nil
	if code := runCLI(a, stdout, stderr, "000000\n000000\n", "login"); code != ExitRejected {
		t.Fatalf("expected bad code login failure exit 4, got %d", code)
	}
	if len(*opened) != 0 {
		t.Fatalf("non-t.me link must not be opened, got %#v", *opened)
	}
	fs.mu.Lock()
	fs.badLoginLink = false
	fs.mu.Unlock()

	// Old credentials must still be intact and working!
	stillProfile, err := a.Store.LoadProfile("default")
	if err != nil || stillProfile.DeviceID != "dev-1" {
		t.Fatalf("old credentials were overwritten on failed login! got %#v", stillProfile)
	}
	if code := runCLI(a, stdout, stderr, "", "whoami"); code != ExitOK || !strings.Contains(stdout.String(), `"id":"dev-1"`) {
		t.Fatalf("whoami with preserved creds failed: code=%d out=%s", code, stdout.String())
	}

	// 4. Two-step login on separate profile (--start then --code).
	if code := runCLI(a, stdout, stderr, "", "login", "--start", "--no-open", "--profile", "agent"); code != ExitOK {
		t.Fatalf("login --start failed: code=%d out=%s", code, stdout.String())
	}
	var startEnv struct {
		OK   bool               `json:"ok"`
		Data api.LoginStartData `json:"data"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &startEnv); err != nil || startEnv.Data.RequestID == "" {
		t.Fatalf("invalid login --start output: %s", stdout.String())
	}
	// First --code gets authorization_pending (exit 4) and keeps pending state.
	if code := runCLI(a, stdout, stderr, "", "login", "--code", "654321", "--request-id", startEnv.Data.RequestID, "--profile", "agent"); code != ExitRejected {
		t.Fatalf("expected authorization_pending exit 4, got %d", code)
	}
	// Second --code completes login!
	if code := runCLI(a, stdout, stderr, "", "login", "--code", "654321", "--profile", "agent"); code != ExitOK {
		t.Fatalf("second login --code failed: code=%d out=%s err=%s", code, stdout.String(), stderr.String())
	}

	// 5. Catalog fetch + etag cache + schema + read (JSON & table).
	if code := runCLI(a, stdout, stderr, "", "schema"); code != ExitOK || !strings.Contains(stdout.String(), `"config.set"`) {
		t.Fatalf("schema list failed: code=%d out=%s", code, stdout.String())
	}
	cachePath, _ := a.Store.CatalogCachePath("default", "dev-1")
	if runtime.GOOS != "windows" {
		info, err := os.Stat(cachePath)
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("catalog cache file perm err=%v info=%v", err, info)
		}
	}
	if code := runCLI(a, stdout, stderr, "", "schema", "config", "set"); code != ExitOK || !strings.Contains(stdout.String(), `"kv":"values"`) {
		t.Fatalf("schema config set failed: code=%d out=%s", code, stdout.String())
	}
	if code := runCLI(a, stdout, stderr, "", "groups", "list"); code != ExitOK || !strings.Contains(stdout.String(), `测试群<A>&B`) {
		t.Fatalf("groups list JSON failed: code=%d out=%s", code, stdout.String())
	}
	if code := runCLI(a, stdout, stderr, "", "groups", "list", "--format", "table"); code != ExitOK || strings.Contains(stdout.String(), "\x1b") {
		t.Fatalf("groups list table failed or leaked ANSI: code=%d out=%q", code, stdout.String())
	}

	// 6. Write preview without --yes -> exit 2; --dry-run -> exit 0.
	if code := runCLI(a, stdout, stderr, "", "config", "set", "--group", "-1001234567890", "points_name=金币"); code != ExitUsageOrPreview {
		t.Fatalf("write without --yes: got exit %d, want 2 (out=%s)", code, stdout.String())
	}
	if !fs.lastConfigDryRun || fs.lastConfigGroupID == nil || *fs.lastConfigGroupID != -1001234567890 {
		t.Fatalf("expected dry_run=true and group -1001234567890, got dry=%v group=%v", fs.lastConfigDryRun, fs.lastConfigGroupID)
	}
	if code := runCLI(a, stdout, stderr, "", "config", "set", "--group", "-1001234567890", "points_name=金币", "--dry-run"); code != ExitOK {
		t.Fatalf("write with --dry-run: got exit %d, want 0", code)
	}

	// 7. Write with --yes and operations polling (passes same group_id to ops.get).
	fs.mu.Lock()
	fs.nextWriteMode = "ops_ok"
	fs.mu.Unlock()
	if code := runCLI(a, stdout, stderr, "", "config", "set", "--group", "-1001234567890", "points_name=金币", "--yes"); code != ExitOK {
		t.Fatalf("write ops_ok failed: code=%d out=%s err=%s", code, stdout.String(), stderr.String())
	}
	fs.mu.Lock()
	op1Group := fs.ops["op-1"].lastGroup
	fs.mu.Unlock()
	if op1Group == nil || *op1Group != -1001234567890 {
		t.Fatalf("ops.get must receive same group_id, got %v", op1Group)
	}

	// --no-wait returns immediately without polling to terminal state.
	fs.mu.Lock()
	fs.nextWriteMode = "ops_timeout"
	fs.mu.Unlock()
	if code := runCLI(a, stdout, stderr, "", "config", "set", "--group", "-1001234567890", "points_name=金币", "--yes", "--no-wait"); code != ExitOK || !strings.Contains(stdout.String(), `"queued"`) {
		t.Fatalf("--no-wait failed: code=%d out=%s", code, stdout.String())
	}

	// Partial success -> exit 5.
	fs.mu.Lock()
	fs.nextWriteMode = "ops_partial"
	fs.mu.Unlock()
	if code := runCLI(a, stdout, stderr, "", "config", "set", "--group", "-1001234567890", "k1=1", "k2=2", "--yes"); code != ExitPartial {
		t.Fatalf("expected partial success exit 5, got %d (out=%s)", code, stdout.String())
	}

	// All operations cancelled/failed -> exit 4.
	fs.mu.Lock()
	fs.nextWriteMode = "ops_fail"
	fs.mu.Unlock()
	if code := runCLI(a, stdout, stderr, "", "config", "set", "--group", "-1001234567890", "k1=1", "--yes"); code != ExitRejected {
		t.Fatalf("expected failed/cancelled op exit 4, got %d (out=%s)", code, stdout.String())
	}

	// Polling timeout -> exit 6 (outcome_unknown).
	fs.mu.Lock()
	fs.nextWriteMode = "ops_timeout"
	fs.mu.Unlock()
	origSleep := a.Sleep
	a.Sleep = func(ctx context.Context, d time.Duration) error {
		t := time.NewTimer(15 * time.Millisecond)
		defer t.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
			return nil
		}
	}
	if code := runCLI(a, stdout, stderr, "", "config", "set", "--group", "-1001234567890", "k1=1", "--yes", "--timeout", "40ms"); code != ExitOutcomeUnknown {
		t.Fatalf("expected polling timeout exit 6, got %d (out=%s err=%s)", code, stdout.String(), stderr.String())
	}
	a.Sleep = origSleep

	// 8. Write idempotent retry on network error (1 drop -> retries with same request-id and succeeds; 2 drops -> exit 6 outcome_unknown).
	fs.mu.Lock()
	fs.nextWriteMode = "done"
	fs.writeSeenReqIDs = nil
	fs.writeDropCount = 1
	fs.mu.Unlock()
	if code := runCLI(a, stdout, stderr, "", "config", "set", "--group", "-1001234567890", "k=1", "--yes", "--request-id", "idemp-retry-1"); code != ExitOK {
		t.Fatalf("write single network drop retry failed: code=%d out=%s err=%s", code, stdout.String(), stderr.String())
	}
	fs.mu.Lock()
	seen1 := append([]string(nil), fs.writeSeenReqIDs...)
	fs.mu.Unlock()
	if len(seen1) != 2 || seen1[0] != "idemp-retry-1" || seen1[1] != "idemp-retry-1" {
		t.Fatalf("expected 2 attempts with same request_id, got %#v", seen1)
	}

	fs.mu.Lock()
	fs.writeSeenReqIDs = nil
	fs.writeDropCount = 2
	fs.mu.Unlock()
	if code := runCLI(a, stdout, stderr, "", "config", "set", "--group", "-1001234567890", "k=1", "--yes", "--request-id", "idemp-unknown-2"); code != ExitOutcomeUnknown {
		t.Fatalf("expected outcome_unknown exit 6, got %d (out=%s err=%s)", code, stdout.String(), stderr.String())
	}
	if !strings.Contains(stderr.String(), "--request-id idemp-unknown-2") {
		t.Fatalf("expected retry hint with request-id on stderr, got: %s", stderr.String())
	}

	// 9. Error exit codes: 503 unavailable on a write -> 6 (it may have been accepted), 403 forbidden -> 4, usage -> 2.
	fs.mu.Lock()
	fs.nextWriteMode = "error_503"
	fs.mu.Unlock()
	if code := runCLI(a, stdout, stderr, "", "config", "set", "--group", "-1001234567890", "k=1", "--yes"); code != ExitOutcomeUnknown {
		t.Fatalf("expected 503 unavailable exit 6, got %d", code)
	}
	fs.mu.Lock()
	fs.nextWriteMode = "error_403"
	fs.mu.Unlock()
	if code := runCLI(a, stdout, stderr, "", "config", "set", "--group", "-1001234567890", "k=1", "--yes"); code != ExitRejected {
		t.Fatalf("expected 403 forbidden exit 4, got %d", code)
	}
	if code := runCLI(a, stdout, stderr, "", "config", "set", "k=1"); code != ExitUsageOrPreview {
		t.Fatalf("missing required --group: got exit %d, want 2", code)
	}

	// 10. generate:"api_key": preview doesn't create file; --yes creates 0600 file; refuses overwrite; deletes on error; keeps on unknown.
	keyDir := t.TempDir()
	keyOut := filepath.Join(keyDir, "group.key")
	fs.mu.Lock()
	fs.nextWriteMode = "done"
	fs.mu.Unlock()
	if code := runCLI(a, stdout, stderr, "", "api-keys", "create", "--group", "-1001234567890", "--name", "bot", "--out", keyOut, "--dry-run"); code != ExitOK {
		t.Fatalf("api-keys dry-run failed: code=%d out=%s", code, stdout.String())
	}
	if _, err := os.Stat(keyOut); !os.IsNotExist(err) {
		t.Fatalf("dry-run must NOT create --out file")
	}

	if code := runCLI(a, stdout, stderr, "", "api-keys", "create", "--group", "-1001234567890", "--name", "bot", "--out", keyOut, "--yes"); code != ExitOK {
		t.Fatalf("api-keys create failed: code=%d out=%s err=%s", code, stdout.String(), stderr.String())
	}
	keyBytes, err := os.ReadFile(keyOut)
	if err != nil || !strings.HasPrefix(string(keyBytes), "aqk_") {
		t.Fatalf("expected aqk_ key written to --out, got %q err=%v", string(keyBytes), err)
	}
	if runtime.GOOS != "windows" {
		if info, err := os.Stat(keyOut); err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("--out file must be 0600, got %v err=%v", info, err)
		}
	}
	// Refuses to overwrite existing file.
	if code := runCLI(a, stdout, stderr, "", "api-keys", "create", "--group", "-1001234567890", "--name", "bot2", "--out", keyOut, "--yes"); code != ExitUsageOrPreview {
		t.Fatalf("expected refusal to overwrite existing --out file (exit 2), got %d", code)
	}
	// Deletes --out on known server failure.
	keyOutFail := filepath.Join(keyDir, "fail.key")
	fs.mu.Lock()
	fs.nextWriteMode = "api_key_fail"
	fs.mu.Unlock()
	if code := runCLI(a, stdout, stderr, "", "api-keys", "create", "--group", "-1001234567890", "--name", "dup", "--out", keyOutFail, "--yes"); code != ExitUsageOrPreview {
		t.Fatalf("expected api_key_fail exit 2, got %d", code)
	}
	if _, err := os.Stat(keyOutFail); !os.IsNotExist(err) {
		t.Fatalf("--out file must be deleted on known submission failure")
	}
	// Keeps --out on outcome_unknown and informs stderr.
	keyOutUnknown := filepath.Join(keyDir, "unknown.key")
	fs.mu.Lock()
	fs.nextWriteMode = "done"
	fs.writeDropCount = 2
	fs.mu.Unlock()
	if code := runCLI(a, stdout, stderr, "", "api-keys", "create", "--group", "-1001234567890", "--name", "unk", "--out", keyOutUnknown, "--yes"); code != ExitOutcomeUnknown {
		t.Fatalf("expected outcome_unknown exit 6, got %d", code)
	}
	if _, err := os.Stat(keyOutUnknown); err != nil {
		t.Fatalf("--out file must be kept on outcome_unknown, err=%v", err)
	}
	if !strings.Contains(stderr.String(), keyOutUnknown) {
		t.Fatalf("expected stderr to mention kept --out file, got: %s", stderr.String())
	}

	// 11. Built-in `images upload`: rejects non-image, previews without --yes, uploads with --yes.
	badImg := filepath.Join(t.TempDir(), "not-img.txt")
	_ = os.WriteFile(badImg, []byte("hello plain text"), 0o600)
	if code := runCLI(a, stdout, stderr, "", "images", "upload", badImg, "--yes"); code != ExitUsageOrPreview {
		t.Fatalf("non-image must be rejected with exit 2, got %d", code)
	}
	// Minimal valid PNG header + IHDR bytes recognized by http.DetectContentType as image/png.
	pngBytes := []byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A, 0x00, 0x00, 0x00, 0x0D, 0x49, 0x48, 0x44, 0x52}
	pngPath := filepath.Join(t.TempDir(), "pic.png")
	_ = os.WriteFile(pngPath, pngBytes, 0o600)
	if code := runCLI(a, stdout, stderr, "", "images", "upload", pngPath); code != ExitUsageOrPreview {
		t.Fatalf("images upload without --yes: got exit %d, want 2", code)
	}
	if code := runCLI(a, stdout, stderr, "", "images", "upload", pngPath, "--dry-run"); code != ExitOK {
		t.Fatalf("images upload --dry-run: got exit %d, want 0", code)
	}
	if code := runCLI(a, stdout, stderr, "", "images", "upload", pngPath, "--yes"); code != ExitOK {
		t.Fatalf("images upload --yes failed: code=%d out=%s err=%s", code, stdout.String(), stderr.String())
	}
	fs.mu.Lock()
	imgCT, imgLen := fs.lastImageCT, fs.lastImageLen
	fs.mu.Unlock()
	if imgCT != "image/png" || imgLen != len(pngBytes) {
		t.Fatalf("unexpected uploaded image metadata: ct=%q len=%d", imgCT, imgLen)
	}

	// 12. Logout online (revokes on server + deletes local creds) and --local when server is unreachable.
	if code := runCLI(a, stdout, stderr, "", "logout"); code != ExitOK {
		t.Fatalf("logout failed: code=%d out=%s err=%s", code, stdout.String(), stderr.String())
	}
	if _, err := a.Store.LoadProfile("default"); !os.IsNotExist(err) {
		t.Fatalf("profile should be deleted after logout")
	}
	// Shut down server to verify unreachable logout returns exit 3 and --local succeeds.
	fs.server.Close()
	if code := runCLI(a, stdout, stderr, "", "logout", "--profile", "agent"); code != ExitNetwork {
		t.Fatalf("logout against unreachable server without --local: got exit %d, want 3 (out=%s err=%s)", code, stdout.String(), stderr.String())
	}
	if code := runCLI(a, stdout, stderr, "", "logout", "--profile", "agent", "--local"); code != ExitOK {
		t.Fatalf("logout --local failed: code=%d out=%s", code, stdout.String())
	}
	if _, err := a.Store.LoadProfile("agent"); !os.IsNotExist(err) {
		t.Fatalf("agent profile should be deleted after logout --local")
	}
}
