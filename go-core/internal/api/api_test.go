package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"dentry/go-core/internal/db"
)

func TestUnixSocketServeAndEndpoints(t *testing.T) {
	dir := t.TempDir()
	sockPath := filepath.Join(dir, "dentry.sock")
	database, err := db.Open(filepath.Join(dir, "test.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	srv := New(database, Config{SocketPath: sockPath})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.Start(ctx)
	}()

	// Wait for socket to appear
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		c, err := net.DialTimeout("unix", sockPath, 100*time.Millisecond)
		if err == nil {
			_ = c.Close()
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	client := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", sockPath)
			},
		},
	}

	// 1. Health over UDS
	resp, err := client.Get("http://dentry/api/v1/health")
	if err != nil {
		t.Fatalf("health request over UDS failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	if resp.Header.Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("expected no wildcard CORS header, got %q", resp.Header.Get("Access-Control-Allow-Origin"))
	}

	// 2. Analysis endpoint works (native Go ML)
	aResp, err := client.Get("http://dentry/api/v1/analysis")
	if err != nil {
		t.Fatal(err)
	}
	defer aResp.Body.Close()
	if aResp.StatusCode != http.StatusOK {
		t.Fatalf("expected /analysis 200, got %d", aResp.StatusCode)
	}
	var payload map[string]any
	if err := json.NewDecoder(aResp.Body).Decode(&payload); err != nil {
		t.Fatal(err)
	}
	if payload["forecast"] == nil {
		t.Fatalf("expected forecast object in /analysis response")
	}

	// 3. Invalid action mode returns structured JSON error, not null
	badBody, _ := json.Marshal(map[string]any{"ids": []int64{1}, "mode": "bogus"})
	actResp, err := client.Post("http://dentry/api/v1/actions", "application/json", bytes.NewReader(badBody))
	if err != nil {
		t.Fatal(err)
	}
	defer actResp.Body.Close()
	if actResp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422, got %d", actResp.StatusCode)
	}
	var errObj map[string]any
	if err := json.NewDecoder(actResp.Body).Decode(&errObj); err != nil || errObj["error"] == nil {
		t.Fatalf("expected JSON error object, got %v (err=%v)", errObj, err)
	}

	// 4. Browse outside scanned roots is forbidden
	bResp, err := client.Get("http://dentry/api/v1/files/browse?path=/etc")
	if err != nil {
		t.Fatal(err)
	}
	defer bResp.Body.Close()
	if bResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for unscanned root browse, got %d", bResp.StatusCode)
	}

	cancel()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("server shutdown returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("server did not shut down in time")
	}
}
