package api

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/AstroQore/aqbot-cli/internal/auth"
)

const (
	MaxResponseBytes = 16 << 20 // 16 MiB
	MaxImageBytes    = 10 << 20 // 10 MiB
	maxRetryAfter    = 10 * time.Second
)

// RetryMode controls how transient failures are retried.
type RetryMode int

const (
	RetryModeNone   RetryMode = iota
	RetryModeRead             // 1 network retry; bounded 5xx/429 retry respecting Retry-After
	RetryModeUpload           // no retry (not idempotent); a lost response is OutcomeUnknownError
	RetryModeWrite            // 1 network retry with identical request body (same request_id); then OutcomeUnknownError
)

// Envelope is the frozen /cli/v1/* HTTP JSON response envelope.
type Envelope struct {
	OK        bool            `json:"ok"`
	Data      json.RawMessage `json:"data,omitempty"`
	Error     *EnvelopeError  `json:"error,omitempty"`
	RequestID string          `json:"request_id,omitempty"`
}

// EnvelopeError is the error object inside Envelope.
type EnvelopeError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// APIError represents an application-level error returned by the server.
type APIError struct {
	StatusCode int
	Code       string
	Message    string
	RequestID  string
}

func (e *APIError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("%s: %s", e.Code, e.Message)
	}
	return e.Code
}

// NetworkError represents a transport-level or upstream gateway failure.
type NetworkError struct {
	StatusCode int
	Cause      error
}

func (e *NetworkError) Error() string {
	if e.Cause != nil {
		return e.Cause.Error()
	}
	return fmt.Sprintf("网络或服务不可达 (HTTP %d)", e.StatusCode)
}

func (e *NetworkError) Unwrap() error { return e.Cause }

// OutcomeUnknownError indicates a sent write request failed with a network error
// even after idempotent retry, so the server-side state is unknown.
type OutcomeUnknownError struct {
	RequestID string
	Cause     error
}

func (e *OutcomeUnknownError) Error() string {
	if e.Cause != nil {
		return fmt.Sprintf("写请求结果未知 (request_id=%s): %v", e.RequestID, e.Cause)
	}
	return fmt.Sprintf("写请求结果未知 (request_id=%s)", e.RequestID)
}

func (e *OutcomeUnknownError) Unwrap() error { return e.Cause }

// Client talks to /cli/v1/* with Ed25519 signing, strict TLS, no cross-host redirects, and size limits.
type Client struct {
	BaseURL       string
	ClientVersion string
	HTTP          *http.Client
	Now           func() time.Time
	Sleep         func(ctx context.Context, d time.Duration) error
}

// NewClient constructs a hardened HTTP API client for baseURL.
func NewClient(baseURL, clientVersion string, timeout time.Duration) (*Client, error) {
	norm, _, err := auth.NormalizeBaseURL(baseURL)
	if err != nil {
		return nil, err
	}
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{
		MinVersion: tls.VersionTLS12,
	}
	hc := &http.Client{
		Transport: transport,
		Timeout:   timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) == 0 {
				return nil
			}
			if len(via) >= 5 {
				return errors.New("重定向次数过多")
			}
			orig := via[0].URL
			if !strings.EqualFold(req.URL.Host, orig.Host) {
				return fmt.Errorf("拒绝跨主机重定向: %s -> %s", orig.Host, req.URL.Host)
			}
			if strings.EqualFold(orig.Scheme, "https") && !strings.EqualFold(req.URL.Scheme, "https") {
				return errors.New("拒绝从 HTTPS 降级重定向到 HTTP")
			}
			return nil
		},
	}
	return &Client{
		BaseURL:       norm,
		ClientVersion: clientVersion,
		HTTP:          hc,
		Now:           time.Now,
		Sleep:         defaultSleep,
	}, nil
}

func defaultSleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// LoginStartRequest is the body for POST /cli/v1/login/start.
type LoginStartRequest struct {
	PublicKey     string `json:"public_key"`
	DeviceName    string `json:"device_name"`
	Platform      string `json:"platform"`
	ClientVersion string `json:"client_version"`
}

// LoginStartData is the data payload returned by POST /cli/v1/login/start.
type LoginStartData struct {
	RequestID string `json:"request_id"`
	Link      string `json:"link"`
	Pairing   string `json:"pairing"`
	ExpiresIn int    `json:"expires_in"`
}

// LoginCompleteRequest is the body for POST /cli/v1/login/complete.
type LoginCompleteRequest struct {
	RequestID string `json:"request_id"`
	Code      string `json:"code"`
}

// LoginUser is user info returned by login/complete.
type LoginUser struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

// LoginCompleteData is the data payload returned by POST /cli/v1/login/complete.
type LoginCompleteData struct {
	DeviceID  string    `json:"device_id"`
	User      LoginUser `json:"user"`
	Mode      string    `json:"mode"`
	ExpiresAt string    `json:"expires_at"`
}

// CommandRequest is the body for POST /cli/v1/commands/{name}.
type CommandRequest struct {
	Params    map[string]any `json:"params"`
	GroupID   *int64         `json:"group_id,omitempty"`
	DryRun    bool           `json:"dry_run,omitempty"`
	RequestID string         `json:"request_id,omitempty"`
}

// LoginStart starts device login (unsigned).
func (c *Client) LoginStart(ctx context.Context, req LoginStartRequest) (*LoginStartData, string, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, "", err
	}
	data, reqID, err := c.do(ctx, "/cli/v1/login/start", "application/json", body, "", nil, RetryModeNone, "")
	if err != nil {
		return nil, reqID, err
	}
	var out LoginStartData
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, reqID, fmt.Errorf("解析登录启动响应失败: %w", err)
	}
	return &out, reqID, nil
}

// LoginComplete completes device login, signed with device=request_id.
func (c *Client) LoginComplete(ctx context.Context, requestID, code string, priv ed25519.PrivateKey) (*LoginCompleteData, string, error) {
	body, err := json.Marshal(LoginCompleteRequest{
		RequestID: requestID,
		Code:      code,
	})
	if err != nil {
		return nil, "", err
	}
	data, reqID, err := c.do(ctx, "/cli/v1/login/complete", "application/json", body, requestID, priv, RetryModeNone, "")
	if err != nil {
		return nil, reqID, err
	}
	var out LoginCompleteData
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, reqID, fmt.Errorf("解析登录完成响应失败: %w", err)
	}
	return &out, reqID, nil
}

// WhoAmI queries the authenticated identity and device metadata.
func (c *Client) WhoAmI(ctx context.Context, deviceID string, priv ed25519.PrivateKey) (json.RawMessage, string, error) {
	return c.do(ctx, "/cli/v1/whoami", "application/json", []byte("{}"), deviceID, priv, RetryModeRead, "")
}

// FetchCatalog fetches the command catalog with optional cached etag.
func (c *Client) FetchCatalog(ctx context.Context, deviceID string, priv ed25519.PrivateKey, etag string) (json.RawMessage, string, error) {
	body, err := json.Marshal(map[string]string{"etag": etag})
	if err != nil {
		return nil, "", err
	}
	return c.do(ctx, "/cli/v1/catalog", "application/json", body, deviceID, priv, RetryModeRead, "")
}

// Logout revokes the current device on the server.
func (c *Client) Logout(ctx context.Context, deviceID string, priv ed25519.PrivateKey) (json.RawMessage, string, error) {
	return c.do(ctx, "/cli/v1/logout", "application/json", []byte("{}"), deviceID, priv, RetryModeNone, "")
}

// ExecuteCommand calls POST /cli/v1/commands/{name}.
func (c *Client) ExecuteCommand(ctx context.Context, deviceID string, priv ed25519.PrivateKey, name string, payload CommandRequest, retryMode RetryMode) (json.RawMessage, string, error) {
	if payload.Params == nil {
		payload.Params = map[string]any{}
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, "", err
	}
	path := "/cli/v1/commands/" + url.PathEscape(name)
	return c.do(ctx, path, "application/json", body, deviceID, priv, retryMode, payload.RequestID)
}

// UploadImage uploads raw image bytes to POST /cli/v1/images.
func (c *Client) UploadImage(ctx context.Context, deviceID string, priv ed25519.PrivateKey, contentType string, raw []byte, requestID string) (json.RawMessage, string, error) {
	return c.do(ctx, "/cli/v1/images", contentType, raw, deviceID, priv, RetryModeUpload, requestID)
}

func (c *Client) do(
	ctx context.Context,
	apiPath string,
	contentType string,
	body []byte,
	deviceID string,
	priv ed25519.PrivateKey,
	retryMode RetryMode,
	clientRequestID string,
) (json.RawMessage, string, error) {
	fullURL := c.BaseURL + apiPath
	parsedURL, err := url.Parse(fullURL)
	if err != nil {
		return nil, "", err
	}
	if parsedURL.RawQuery != "" {
		return nil, "", errors.New("CLI 请求禁止携带查询参数")
	}

	netRetriesLeft := 0
	statusRetriesLeft := 0
	switch retryMode {
	case RetryModeRead:
		netRetriesLeft = 1
		statusRetriesLeft = 2
	case RetryModeWrite:
		netRetriesLeft = 1
		statusRetriesLeft = 0
	}

	isWrite := retryMode == RetryModeWrite || retryMode == RetryModeUpload
	// Once a write may have reached the server, only a success is conclusive: a
	// refusal of the retry says nothing about the first attempt.
	maybeApplied := false
	failure := func(err error) error {
		if isWrite && maybeApplied {
			return &OutcomeUnknownError{RequestID: clientRequestID, Cause: err}
		}
		var ae *APIError
		var ne *NetworkError
		if errors.As(err, &ae) || errors.As(err, &ne) {
			return err
		}
		return &NetworkError{Cause: err}
	}
	statusAttempt := 0
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, fullURL, bytes.NewReader(body))
		if err != nil {
			return nil, "", err
		}
		req.Header.Set("Content-Type", contentType)
		req.Header.Set("Accept", "application/json")
		ua := "aqbot-cli"
		if c.ClientVersion != "" {
			ua += "/" + c.ClientVersion
		}
		req.Header.Set("User-Agent", ua)

		if priv != nil {
			nowFn := c.Now
			if nowFn == nil {
				nowFn = time.Now
			}
			ts := nowFn().Unix()
			nonce, err := auth.GenerateNonce()
			if err != nil {
				return nil, "", err
			}
			sig, _ := auth.SignRequest(priv, http.MethodPost, req.URL.Path, body, ts, nonce, deviceID)
			req.Header.Set("X-AQ-Device", deviceID)
			req.Header.Set("X-AQ-Time", strconv.FormatInt(ts, 10))
			req.Header.Set("X-AQ-Nonce", nonce)
			req.Header.Set("X-AQ-Sign", sig)
		}

		resp, err := c.HTTP.Do(req)
		if err != nil {
			maybeApplied = maybeApplied || !neverSent(err)
			if netRetriesLeft > 0 && !errors.Is(ctx.Err(), context.Canceled) {
				netRetriesLeft--
				if c.sleep(ctx, 250*time.Millisecond) == nil {
					continue
				}
			}
			return nil, clientRequestID, failure(err)
		}

		rawResp, readErr := readLimited(resp.Body, MaxResponseBytes)
		_ = resp.Body.Close()
		if readErr != nil {
			// Body read error on an active HTTP response behaves like a transport error unless it's size overflow.
			maybeApplied = true
			tooLarge := errors.Is(readErr, errResponseTooLarge)
			if tooLarge && !isWrite {
				return nil, "", readErr
			}
			if netRetriesLeft > 0 && !tooLarge {
				netRetriesLeft--
				continue
			}
			return nil, clientRequestID, failure(readErr)
		}

		if (resp.StatusCode == http.StatusTooManyRequests || (resp.StatusCode >= 500 && resp.StatusCode <= 599)) && statusRetriesLeft > 0 {
			statusRetriesLeft--
			statusAttempt++
			delay := parseRetryAfter(resp.Header.Get("Retry-After"), statusAttempt, c.now())
			if sleepErr := c.sleep(ctx, delay); sleepErr == nil {
				continue
			}
		}

		var env Envelope
		if err := json.Unmarshal(rawResp, &env); err != nil {
			// A bare 5xx or an unreadable success comes from a proxy: the write may have gone through.
			maybeApplied = maybeApplied || resp.StatusCode >= 500 || resp.StatusCode < 300
			if isWrite || resp.StatusCode >= 500 {
				return nil, clientRequestID, failure(&NetworkError{
					StatusCode: resp.StatusCode,
					Cause:      fmt.Errorf("服务返回非预期响应 (HTTP %d)", resp.StatusCode),
				})
			}
			return nil, "", fmt.Errorf("解析服务端响应失败 (HTTP %d): %w", resp.StatusCode, err)
		}

		// The caller's own id is the one a write can be retried with; the server's
		// only traces this HTTP request.
		respReqID := clientRequestID
		if respReqID == "" {
			respReqID = env.RequestID
		}

		if !env.OK || resp.StatusCode >= 400 {
			code := "server_error"
			msg := fmt.Sprintf("请求失败 (HTTP %d)", resp.StatusCode)
			if env.Error != nil {
				if env.Error.Code != "" {
					code = env.Error.Code
				}
				if env.Error.Message != "" {
					msg = env.Error.Message
				}
			} else if resp.StatusCode == http.StatusServiceUnavailable {
				code = "unavailable"
				msg = "服务暂时不可用"
			}
			// These refusals are issued before the server accepts anything.
			maybeApplied = maybeApplied || (resp.StatusCode >= 500 && !refusedBeforeAccepting[code])
			return nil, respReqID, failure(&APIError{
				StatusCode: resp.StatusCode,
				Code:       code,
				Message:    msg,
				RequestID:  respReqID,
			})
		}

		return env.Data, respReqID, nil
	}
}

var refusedBeforeAccepting = map[string]bool{"authority_unavailable": true, "draining": true, "cli_disabled": true}

// neverSent reports a failure to connect, before any byte of the request left.
func neverSent(err error) bool {
	var op *net.OpError
	return errors.As(err, &op) && op.Op == "dial"
}

var errResponseTooLarge = fmt.Errorf("服务端响应超过上限 (%d MiB)", MaxResponseBytes>>20)

func readLimited(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, errResponseTooLarge
	}
	return data, nil
}

func (c *Client) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *Client) sleep(ctx context.Context, d time.Duration) error {
	if c.Sleep != nil {
		return c.Sleep(ctx, d)
	}
	return defaultSleep(ctx, d)
}

func parseRetryAfter(val string, attempt int, now time.Time) time.Duration {
	val = strings.TrimSpace(val)
	if val != "" {
		if secs, err := strconv.Atoi(val); err == nil && secs >= 0 {
			d := time.Duration(secs) * time.Second
			if d > maxRetryAfter {
				return maxRetryAfter
			}
			return d
		}
		if t, err := http.ParseTime(val); err == nil {
			d := t.Sub(now)
			if d < 0 {
				return 0
			}
			if d > maxRetryAfter {
				return maxRetryAfter
			}
			return d
		}
	}
	d := time.Duration(attempt) * 300 * time.Millisecond
	if d > maxRetryAfter {
		return maxRetryAfter
	}
	return d
}
