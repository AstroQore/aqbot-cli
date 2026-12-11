package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AstroQore/aqbot-cli/internal/auth"
)

func TestClientRejectsCrossHostRedirect(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"ok":true,"data":{}}`))
	}))
	defer other.Close()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/cli/v1/whoami", http.StatusTemporaryRedirect)
	}))
	defer srv.Close()

	c, err := NewClient(srv.URL, "0.1.0", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	c.Sleep = func(context.Context, time.Duration) error { return nil }
	_, priv, _ := auth.GenerateKeyPair()
	_, _, err = c.WhoAmI(context.Background(), "dev-1", priv)
	if err == nil || !strings.Contains(err.Error(), "跨主机重定向") {
		t.Fatalf("expected cross-host redirect rejection, got: %v", err)
	}
}

func TestClientResponseSizeLimit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"data":"`))
		chunk := make([]byte, 1<<20)
		for i := range chunk {
			chunk[i] = 'a'
		}
		for i := 0; i < 17; i++ {
			_, _ = w.Write(chunk)
		}
		_, _ = w.Write([]byte(`"}`))
	}))
	defer srv.Close()

	c, err := NewClient(srv.URL, "0.1.0", 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_, priv, _ := auth.GenerateKeyPair()
	_, _, err = c.WhoAmI(context.Background(), "dev-1", priv)
	if err == nil || !strings.Contains(err.Error(), "16 MiB") {
		t.Fatalf("expected 16 MiB size limit error, got: %v", err)
	}
}

func TestReadRetryOn429AndWriteNoRetryOn503(t *testing.T) {
	var readHits atomic.Int32
	var writeHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/cli/v1/whoami":
			if readHits.Add(1) == 1 {
				w.Header().Set("Retry-After", "0")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"ok":false,"error":{"code":"rate_limited","message":"too many"}}`))
				return
			}
			_, _ = w.Write([]byte(`{"ok":true,"data":{"ok":1},"request_id":"r1"}`))
		case "/cli/v1/commands/config.set":
			writeHits.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"ok":false,"error":{"code":"unavailable","message":"busy"},"request_id":"r2"}`))
		}
	}))
	defer srv.Close()

	c, err := NewClient(srv.URL, "0.1.0", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	c.Sleep = func(context.Context, time.Duration) error { return nil }
	_, priv, _ := auth.GenerateKeyPair()

	if _, _, err := c.WhoAmI(context.Background(), "dev-1", priv); err != nil {
		t.Fatalf("expected read retry to succeed, got: %v", err)
	}
	if readHits.Load() != 2 {
		t.Fatalf("read hits = %d, want 2", readHits.Load())
	}

	_, _, err = c.ExecuteCommand(context.Background(), "dev-1", priv, "config.set", CommandRequest{
		Params:    map[string]any{},
		RequestID: "req-w1",
	}, RetryModeWrite)
	var ae *APIError
	if !errors.As(err, &ae) || ae.Code != "unavailable" {
		t.Fatalf("expected APIError unavailable, got %v", err)
	}
	if writeHits.Load() != 1 {
		t.Fatalf("write must not retry 503 automatically; hits = %d, want 1", writeHits.Load())
	}
}

func TestWriteIdempotentNetworkRetryUsesSameRequestID(t *testing.T) {
	var attempts atomic.Int32
	var seenReqIDs []string
	var seenNonces []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body CommandRequest
		_ = json.NewDecoder(r.Body).Decode(&body)
		seenReqIDs = append(seenReqIDs, body.RequestID)
		seenNonces = append(seenNonces, r.Header.Get("X-AQ-Nonce"))
		if attempts.Add(1) == 1 {
			// Force abrupt EOF (network error after request reached server).
			hj, ok := w.(http.Hijacker)
			if ok {
				conn, _, err := hj.Hijack()
				if err == nil {
					_ = conn.Close()
					return
				}
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"data":{"done":true},"request_id":"` + body.RequestID + `"}`))
	}))
	defer srv.Close()

	c, err := NewClient(srv.URL, "0.1.0", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	c.Sleep = func(context.Context, time.Duration) error { return nil }
	_, priv, _ := auth.GenerateKeyPair()

	_, reqID, err := c.ExecuteCommand(context.Background(), "dev-1", priv, "config.set", CommandRequest{
		Params:    map[string]any{"k": "v"},
		RequestID: "fixed-idemp-123",
	}, RetryModeWrite)
	if err != nil {
		t.Fatalf("expected write network retry to succeed, got: %v", err)
	}
	if reqID != "fixed-idemp-123" {
		t.Fatalf("reqID = %q, want fixed-idemp-123", reqID)
	}
	if len(seenReqIDs) != 2 || seenReqIDs[0] != "fixed-idemp-123" || seenReqIDs[1] != "fixed-idemp-123" {
		t.Fatalf("expected both attempts to carry same request_id, got %#v", seenReqIDs)
	}
	if seenNonces[0] == seenNonces[1] {
		t.Fatalf("expected retry to use a fresh X-AQ-Nonce")
	}
}

func TestRefusedWriteRetryLeavesTheOutcomeUnknown(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) == 1 {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				_ = conn.Close()
			}
			return
		}
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"ok":false,"error":{"code":"forbidden","message":"no"},"request_id":"trace"}`))
	}))
	defer srv.Close()
	c, err := NewClient(srv.URL, "0.1.0", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	c.Sleep = func(context.Context, time.Duration) error { return nil }
	_, priv, _ := auth.GenerateKeyPair()
	write := func() error {
		_, _, err := c.ExecuteCommand(context.Background(), "dev-1", priv, "config.set", CommandRequest{RequestID: "mine"}, RetryModeWrite)
		return err
	}
	var unknown *OutcomeUnknownError
	if err := write(); !errors.As(err, &unknown) || unknown.RequestID != "mine" {
		t.Fatalf("first attempt may have applied, got %v", err)
	}
	var refused *APIError
	if err := write(); !errors.As(err, &refused) || refused.RequestID != "mine" {
		t.Fatalf("a plain refusal is conclusive and keeps the caller's id, got %v", err)
	}
	srv.Close()
	c.HTTP.CloseIdleConnections()
	var offline *NetworkError
	if err := write(); !errors.As(err, &offline) || errors.As(err, &unknown) {
		t.Fatalf("an unreachable server never received the write, got %v", err)
	}
}

func TestRestartingServerIsNotAnUnknownOutcome(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"ok":false,"error":{"code":"draining","message":"busy"}}`))
	}))
	defer srv.Close()
	c, err := NewClient(srv.URL, "0.1.0", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_, priv, _ := auth.GenerateKeyPair()
	_, _, err = c.ExecuteCommand(context.Background(), "dev-1", priv, "config.set", CommandRequest{RequestID: "mine"}, RetryModeWrite)
	var refused *APIError
	var unknown *OutcomeUnknownError
	if !errors.As(err, &refused) || errors.As(err, &unknown) || refused.Code != "draining" {
		t.Fatalf("a server that is restarting accepted nothing, got %v", err)
	}
}
