package web_test

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/proto-tap/sql-tap/broker"
	"github.com/proto-tap/sql-tap/proxy"
	"github.com/proto-tap/sql-tap/web"
)

func TestStaticFiles(t *testing.T) {
	t.Parallel()

	srv := web.New(broker.New(8), nil)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	ctx := context.Background()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("got status %d, want 200", resp.StatusCode)
	}
	ct := resp.Header.Get("Content-Type")
	if !strings.Contains(ct, "text/html") {
		t.Fatalf("got Content-Type %q, want text/html", ct)
	}
}

func TestSSE_ReceivesEvents(t *testing.T) {
	t.Parallel()

	b := broker.New(8)
	srv := web.New(b, nil)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/events", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()

	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("got Content-Type %q, want text/event-stream", ct)
	}
	if origin := resp.Header.Get("Access-Control-Allow-Origin"); origin != "" {
		t.Fatalf("got Access-Control-Allow-Origin %q, want none", origin)
	}

	// Wait for subscription to be registered.
	time.Sleep(50 * time.Millisecond)

	b.Publish(proxy.Event{
		ID:        "test-1",
		Op:        proxy.OpQuery,
		Query:     "SELECT 1",
		StartTime: time.Date(2026, 2, 20, 15, 4, 5, 0, time.UTC),
		Duration:  5 * time.Millisecond,
	})

	scanner := bufio.NewScanner(resp.Body)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		data := strings.TrimPrefix(line, "data: ")

		var ev struct {
			ID         string  `json:"id"`
			Op         string  `json:"op"`
			Query      string  `json:"query"`
			DurationMs float64 `json:"duration_ms"`
		}
		if err := json.Unmarshal([]byte(data), &ev); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if ev.ID != "test-1" {
			t.Fatalf("got ID %q, want test-1", ev.ID)
		}
		if ev.Op != "Query" {
			t.Fatalf("got Op %q, want Query", ev.Op)
		}
		if ev.Query != "SELECT 1" {
			t.Fatalf("got Query %q, want SELECT 1", ev.Query)
		}
		if ev.DurationMs < 4.9 || ev.DurationMs > 5.1 {
			t.Fatalf("got DurationMs %f, want ~5.0", ev.DurationMs)
		}
		return // success
	}
	t.Fatal("no SSE data received")
}

func TestSSE_DisconnectUnsubscribes(t *testing.T) {
	t.Parallel()

	b := broker.New(8)
	srv := web.New(b, nil)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/events", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}

	time.Sleep(50 * time.Millisecond)
	if n := b.SubscriberCount(); n != 1 {
		t.Fatalf("got %d subscribers, want 1", n)
	}

	cancel()
	_ = resp.Body.Close()

	// Wait for cleanup.
	time.Sleep(100 * time.Millisecond)
	if n := b.SubscriberCount(); n != 0 {
		t.Fatalf("got %d subscribers after disconnect, want 0", n)
	}
}

func TestExplain_NotConfigured(t *testing.T) {
	t.Parallel()

	srv := web.New(broker.New(8), nil)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	body := strings.NewReader(`{"query":"SELECT 1","args":[],"analyze":false}`)
	ctx := context.Background()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/api/explain", body)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("got status %d, want 503", resp.StatusCode)
	}

	var result struct {
		Error string `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(result.Error, "not configured") {
		t.Fatalf("got error %q, want contains 'not configured'", result.Error)
	}
}

func TestExplain_RequestChecks(t *testing.T) {
	t.Parallel()

	// Without an EXPLAIN client, a request that passes the checks gets 503.
	tests := []struct {
		name    string
		headers map[string]string
		want    int
	}{
		{
			name:    "same origin",
			headers: map[string]string{"Content-Type": "application/json", "Sec-Fetch-Site": "same-origin"},
			want:    http.StatusServiceUnavailable,
		},
		{
			name:    "same origin without fetch metadata",
			headers: map[string]string{"Content-Type": "application/json", "Origin": "http://localhost:8080"},
			want:    http.StatusServiceUnavailable,
		},
		{
			name:    "JSON with charset",
			headers: map[string]string{"Content-Type": "application/json; charset=utf-8"},
			want:    http.StatusServiceUnavailable,
		},
		{
			name:    "cross site",
			headers: map[string]string{"Content-Type": "application/json", "Sec-Fetch-Site": "cross-site"},
			want:    http.StatusForbidden,
		},
		{
			name:    "another port on localhost",
			headers: map[string]string{"Content-Type": "application/json", "Sec-Fetch-Site": "same-site"},
			want:    http.StatusForbidden,
		},
		{
			name:    "cross origin without fetch metadata",
			headers: map[string]string{"Content-Type": "application/json", "Origin": "https://evil.example"},
			want:    http.StatusForbidden,
		},
		{
			name:    "opaque origin",
			headers: map[string]string{"Content-Type": "application/json", "Origin": "null"},
			want:    http.StatusForbidden,
		},
		{
			name:    "plain text",
			headers: map[string]string{"Content-Type": "text/plain"},
			want:    http.StatusUnsupportedMediaType,
		},
		{
			name: "no content type",
			want: http.StatusUnsupportedMediaType,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			body := strings.NewReader(`{"query":"DELETE FROM users","analyze":true}`)
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://localhost:8080/api/explain", body)
			for k, v := range tt.headers {
				req.Header.Set(k, v)
			}
			rec := httptest.NewRecorder()
			web.New(broker.New(8), nil).Handler().ServeHTTP(rec, req)

			if rec.Code != tt.want {
				t.Fatalf("got status %d, want %d", rec.Code, tt.want)
			}
		})
	}
}

func TestHostCheck(t *testing.T) {
	t.Parallel()

	tests := []struct {
		host string
		want int
	}{
		{"localhost", http.StatusOK},
		{"localhost:8080", http.StatusOK},
		{"LOCALHOST:8080", http.StatusOK},
		{"app.localhost:8080", http.StatusOK},
		{"127.0.0.1:8080", http.StatusOK},
		{"192.168.1.10:8080", http.StatusOK},
		{"[::1]", http.StatusOK},
		{"[::1]:8080", http.StatusOK},
		{"", http.StatusForbidden},
		{"evil.example", http.StatusForbidden},
		{"evil.example:8080", http.StatusForbidden},
		{"localhost.evil.example:8080", http.StatusForbidden},
		{"127.0.0.1.evil.example:8080", http.StatusForbidden},
		{"notlocalhost:8080", http.StatusForbidden},
	}

	for _, tt := range tests {
		t.Run(tt.host, func(t *testing.T) {
			t.Parallel()

			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
			req.Host = tt.host
			rec := httptest.NewRecorder()
			web.New(broker.New(8), nil).Handler().ServeHTTP(rec, req)

			if rec.Code != tt.want {
				t.Fatalf("got status %d, want %d", rec.Code, tt.want)
			}
		})
	}
}

func TestForbidsFraming(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		method      string
		url         string
		contentType string
		want        int
	}{
		{"index", http.MethodGet, "http://localhost/", "", http.StatusOK},
		{"script", http.MethodGet, "http://localhost/app.js", "", http.StatusOK},
		{"redirect", http.MethodGet, "http://localhost/index.html", "", http.StatusMovedPermanently},
		{"not found", http.MethodGet, "http://localhost/missing", "", http.StatusNotFound},
		{"method not allowed", http.MethodPost, "http://localhost/", "", http.StatusMethodNotAllowed},
		{"events", http.MethodGet, "http://localhost/api/events", "", http.StatusOK},
		{"explain", http.MethodPost, "http://localhost/api/explain", "application/json", http.StatusServiceUnavailable},
		{"plain text", http.MethodPost, "http://localhost/api/explain", "text/plain", http.StatusUnsupportedMediaType},
		{"rejected host", http.MethodGet, "http://evil.example/", "", http.StatusForbidden},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			// A canceled context makes the event stream return after its headers.
			ctx, cancel := context.WithCancel(t.Context())
			cancel()

			req := httptest.NewRequestWithContext(ctx, tt.method, tt.url, strings.NewReader("{}"))
			req.Header.Set("Content-Type", tt.contentType)
			rec := httptest.NewRecorder()
			web.New(broker.New(8), nil).Handler().ServeHTTP(rec, req)

			if rec.Code != tt.want {
				t.Fatalf("got status %d, want %d", rec.Code, tt.want)
			}
			if got, want := rec.Header().Get("Content-Security-Policy"), "frame-ancestors 'none'"; got != want {
				t.Errorf("got Content-Security-Policy %q, want %q", got, want)
			}
			if got, want := rec.Header().Get("X-Frame-Options"), "DENY"; got != want {
				t.Errorf("got X-Frame-Options %q, want %q", got, want)
			}
		})
	}
}
