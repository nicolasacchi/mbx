package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// --- pure retry helpers (no network) ---

func TestShouldRetryStatus(t *testing.T) {
	retry := []int{429, 500, 502, 503, 599}
	noRetry := []int{200, 201, 400, 401, 404, 600}
	for _, c := range retry {
		if !shouldRetryStatus("GET", false, c) {
			t.Errorf("status %d should be retryable", c)
		}
	}
	for _, c := range noRetry {
		if shouldRetryStatus("GET", false, c) {
			t.Errorf("status %d should not be retryable", c)
		}
	}
}

func TestParseRetryAfter(t *testing.T) {
	cases := []struct {
		in   string
		want time.Duration
	}{
		{"", 0},
		{"5", 5 * time.Second},
		{"0", 0},   // non-positive ignored
		{"-3", 0},  // negative ignored
		{"abc", 0}, // HTTP-date form not parsed -> 0
	}
	for _, tc := range cases {
		if got := parseRetryAfter(tc.in); got != tc.want {
			t.Errorf("parseRetryAfter(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

func TestBackoffDelay_HonorsRetryAfter(t *testing.T) {
	err := retryableErr{apiErr: &APIError{StatusCode: 429}, retryAfter: 7 * time.Second}
	if got := backoffDelay(err, 1, time.Second); got != 7*time.Second {
		t.Errorf("backoffDelay should honor Retry-After: got %v", got)
	}
	// Without Retry-After, attempt 1 base is 1s plus <500ms jitter (production baseUnit).
	d := backoffDelay(errors.New("x"), 1, time.Second)
	if d < time.Second || d >= time.Second+500*time.Millisecond {
		t.Errorf("attempt-1 backoff out of range: %v", d)
	}
}

// TestBackoffDelay_JitterScalesWithBaseUnit pins the W5-review fix: jitter
// must scale with baseUnit (not stay a hardcoded 500ms), otherwise a test
// passing a small baseUnit (e.g. 1ms, via SetRetryTuningForTests) would
// still pay up to 500ms of jitter per retry — defeating the speedup.
func TestBackoffDelay_JitterScalesWithBaseUnit(t *testing.T) {
	d := backoffDelay(errors.New("x"), 1, time.Millisecond)
	if d >= 2*time.Millisecond {
		t.Errorf("attempt-1 backoff with a 1ms baseUnit = %v, want < 2ms (jitter must scale down)", d)
	}
}

// --- httptest-backed client (injectable baseURL) ---

func TestClient_Get_SetsAuthHeaderAndReturnsBody(t *testing.T) {
	var gotKey, gotAccept string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotKey = r.Header.Get("X-API-Key")
		gotAccept = r.Header.Get("Accept")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	c := New(srv.URL, "read-key", "write-key", false, 5*time.Second)
	body, err := c.Get(context.Background(), "/api/user/current", nil)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if gotKey != "read-key" {
		t.Errorf("read path must use the read key, got %q", gotKey)
	}
	if gotAccept != "application/json" {
		t.Errorf("Accept header = %q", gotAccept)
	}
	if string(body) != `{"ok":true}` {
		t.Errorf("body = %s", body)
	}
}

func TestClient_PostWrite_UsesWriteKey(t *testing.T) {
	var gotKey string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotKey = r.Header.Get("X-API-Key")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	c := New(srv.URL, "read-key", "write-key", false, 5*time.Second)
	if _, err := c.PostWrite(context.Background(), "/api/dashboard", map[string]any{"name": "x"}); err != nil {
		t.Fatalf("PostWrite: %v", err)
	}
	if gotKey != "write-key" {
		t.Errorf("write path must use the write key, got %q", gotKey)
	}
}

// TestClient_Get_TimeoutClassifiesAsTimeout pins W7 end-to-end through
// do(): a handler that never responds, combined with a short deadline, must
// surface a *APIError whose Kind() is "timeout" (not the bare, unclassified
// error do() used to return via "max retries exceeded: %w"). Uses a request
// context deadline rather than a short http.Client.Timeout (which the CLI's
// --timeout flag maps to) purely for test speed — a short client.Timeout
// hits the SAME outcome but only after do()'s full 3-retry exponential
// backoff (~7s wall time), since every attempt independently re-times-out;
// a context deadline instead fires do()'s ctx.Done() early-return on the
// very first backoff wait, which is functionally the same classification
// path (ctx.Err() == context.DeadlineExceeded either way).
func TestClient_Get_TimeoutClassifiesAsTimeout(t *testing.T) {
	block := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-block // never respond until told to
	}))
	// httptest.Server.Close() blocks until all outstanding requests finish —
	// with a handler that blocks forever, Close() would deadlock unless
	// `block` is closed FIRST. Order matters: this defer must be registered
	// (and therefore run) before any defer that could out-live it.
	defer func() {
		close(block)
		srv.Close()
	}()

	c := New(srv.URL, "k", "", false, 5*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, err := c.Get(ctx, "/api/dataset", nil)
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("want *APIError, got %T: %v", err, err)
	}
	if apiErr.Kind() != "timeout" {
		t.Errorf("Kind() = %q, want timeout", apiErr.Kind())
	}
	if apiErr.ExitCode() != 1 {
		t.Errorf("ExitCode() = %d, want 1", apiErr.ExitCode())
	}
}

// TestClient_Get_ConnectionRefusedClassifiesAsNetwork pins W7 end-to-end for
// a dead endpoint (server closed, port no longer listening) — the classic
// "forgot dangerouslyDisableSandbox" shape.
//
// Connection-refused isn't status-based, so do()'s retry loop always retries
// it up to maxRetries regardless of tuning — SetRetryTuningForTests(1, 1ms)
// here just makes the wait between attempts (and the number of attempts)
// negligible; it doesn't change what gets asserted (Kind()/ExitCode() are
// computed from the SAME classifyTransportErr(cause) on the SAME underlying
// connection-refused error either way — see the W5 carried-review item this
// pins: production paid ~7.5s of real exponential backoff here on every run).
func TestClient_Get_ConnectionRefusedClassifiesAsNetwork(t *testing.T) {
	defer SetRetryTuningForTests(1, time.Millisecond)()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	deadURL := srv.URL
	srv.Close() // nothing listens on deadURL anymore -> connection refused

	c := New(deadURL, "k", "", false, 2*time.Second)
	_, err := c.Get(context.Background(), "/api/dataset", nil)
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("want *APIError, got %T: %v", err, err)
	}
	if apiErr.Kind() != "network" {
		t.Errorf("Kind() = %q, want network", apiErr.Kind())
	}
	if apiErr.ExitCode() != 1 {
		t.Errorf("ExitCode() = %d, want 1", apiErr.ExitCode())
	}
}

// TestClient_PostStream_ConnectionRefusedClassifiesAsNetwork pins the
// PostStream path (no retry loop — see the doc comment on PostStream)
// separately from do(): its transport-error branch must also wrap into a
// typed, classified *APIError (carried finding B's prerequisite — the CSV
// export path needs a typed error for the error envelope).
func TestClient_PostStream_ConnectionRefusedClassifiesAsNetwork(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	deadURL := srv.URL
	srv.Close()

	c := New(deadURL, "k", "", false, 2*time.Second)
	_, err := c.PostStream(context.Background(), "/api/dataset/csv", map[string]any{"q": 1})
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("want *APIError, got %T: %v", err, err)
	}
	if apiErr.Kind() != "network" {
		t.Errorf("Kind() = %q, want network", apiErr.Kind())
	}
}

func TestClient_NonRetryableErrorReturnsAPIError(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"not found"}`))
	}))
	defer srv.Close()

	c := New(srv.URL, "k", "", false, 5*time.Second)
	_, err := c.Get(context.Background(), "/api/card/999", nil)
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("want *APIError, got %T %v", err, err)
	}
	if apiErr.Kind() != "not_found" {
		t.Errorf("Kind() = %q, want not_found", apiErr.Kind())
	}
	if hits != 1 {
		t.Errorf("404 must not be retried: %d requests", hits)
	}
}

// TestClient_Get_TruncatedBodyClassifiesAsNetwork pins the review's HIGH
// fix: do() used to discard io.ReadAll's error (respBody, _ := io.ReadAll(...)),
// so a connection that dropped mid-body — cleanly, at a JSON element
// boundary — returned (partialBody, nil) instead of an error. gjson doesn't
// validate strict JSON, so a caller checking e.g. gjson.GetBytes(resp,
// "dashcards").IsArray() would silently get a truncated array back as if it
// were complete (the exact shape that made dashboards add-card's
// GET-then-PUT unsafe: a truncated GET could pass the "dashcards key
// exists" assert with data quietly missing, and the follow-up PUT would
// delete the missing cards). The handler here declares a Content-Length far
// longer than the bytes it actually writes, then closes the connection —
// the client's read gets fewer bytes than promised before EOF, which is
// exactly io.ErrUnexpectedEOF's contract.
func TestClient_Get_TruncatedBodyClassifiesAsNetwork(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Fatal("ResponseWriter does not support hijacking")
		}
		conn, bufrw, err := hj.Hijack()
		if err != nil {
			t.Fatalf("hijack: %v", err)
		}
		defer conn.Close()
		body := `{"id":42,"dashcards":[{"id":1,"card_id":10}`
		fmt.Fprintf(bufrw, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n%s", len(body)+200, body)
		_ = bufrw.Flush()
	}))
	defer srv.Close()

	c := New(srv.URL, "k", "", false, 2*time.Second)
	_, err := c.Get(context.Background(), "/api/dashboard/42", nil)
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("want *APIError for a truncated body, got %T: %v", err, err)
	}
	if apiErr.StatusCode != 0 {
		t.Errorf("StatusCode = %d, want 0 (transport-classified — the truncated response's HTTP 200 must not leak through as a success)", apiErr.StatusCode)
	}
	if apiErr.Kind() != "network" {
		t.Errorf("Kind() = %q, want network (io.ErrUnexpectedEOF)", apiErr.Kind())
	}
}

// TestClient_PostStream_TruncatedErrorBodyClassifiesAsNetwork pins the same
// fix at PostStream's non-2xx drain-for-error-message site (client.go
// ~line 139) — a truncated read while fetching the error body must not
// silently report a status-code error with an empty/partial Body.
func TestClient_PostStream_TruncatedErrorBodyClassifiesAsNetwork(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Fatal("ResponseWriter does not support hijacking")
		}
		conn, bufrw, err := hj.Hijack()
		if err != nil {
			t.Fatalf("hijack: %v", err)
		}
		defer conn.Close()
		body := `{"error":"bad query"`
		fmt.Fprintf(bufrw, "HTTP/1.1 400 Bad Request\r\nContent-Length: %d\r\n\r\n%s", len(body)+200, body)
		_ = bufrw.Flush()
	}))
	defer srv.Close()

	c := New(srv.URL, "k", "", false, 2*time.Second)
	_, err := c.PostStream(context.Background(), "/api/dataset/csv", map[string]any{"q": 1})
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("want *APIError for a truncated error body, got %T: %v", err, err)
	}
	if apiErr.Kind() != "network" {
		t.Errorf("Kind() = %q, want network", apiErr.Kind())
	}
}

// --- retry rule: transport errors/5xx only for reads and read-only POSTs;
// 429 for reads and POSTs; PUT/DELETE/PATCH never; never after the client's
// own timeout.

func TestShouldRetryStatus_ByMethod(t *testing.T) {
	cases := []struct {
		method   string
		readOnly bool
		code     int
		want     bool
	}{
		{"POST", false, 429, true},
		{"POST", false, 502, false},
		{"POST", false, 503, false},
		{"POST", true, 503, true},
		{"POST", true, 429, true},
		{"POST", true, 500, false},
		{"POST", true, 502, false},
		{"POST", true, 504, false},
		// PUT/DELETE/PATCH are never retried, not even on 429: mbx's PUT
		// replaces server state with a body built from an earlier read.
		{"PUT", false, 429, false},
		{"PUT", false, 502, false},
		{"PUT", false, 503, false},
		{"PUT", false, 504, false},
		{"DELETE", false, 503, false},
		{"PATCH", false, 429, false},
		{"GET", false, 429, true},
		{"GET", false, 500, true},
		{"GET", false, 404, false},
	}
	for _, tc := range cases {
		if got := shouldRetryStatus(tc.method, tc.readOnly, tc.code); got != tc.want {
			t.Errorf("%s ro=%v %d: got %v want %v", tc.method, tc.readOnly, tc.code, got, tc.want)
		}
	}
}

func TestParseRetryAfter_Capped(t *testing.T) {
	if got := parseRetryAfter("3600"); got != MaxRetryAfter {
		t.Errorf("Retry-After must be capped at %v, got %v", MaxRetryAfter, got)
	}
}

func TestClient_WritePost5xxNotRetried(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer srv.Close()
	defer SetRetryTuningForTests(3, time.Millisecond)()
	c := New(srv.URL, "k", "w", false, 5*time.Second)
	if _, err := c.PostWrite(context.Background(), "/api/card", map[string]any{}); err == nil {
		t.Fatal("want error")
	}
	if hits != 1 {
		t.Errorf("write POST 502 must not be retried: %d hits", hits)
	}
}

func TestClient_ReadOnlyPost5xxRetried(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		if hits < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	defer SetRetryTuningForTests(3, time.Millisecond)()
	c := New(srv.URL, "k", "", false, 5*time.Second)
	if _, err := c.PostQuery(context.Background(), "/api/dataset", map[string]any{}); err != nil {
		t.Fatalf("PostQuery: %v", err)
	}
	if hits != 3 {
		t.Errorf("hits = %d, want 3", hits)
	}
}

func TestClient_Write429Retried(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		if hits == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	defer SetRetryTuningForTests(3, time.Millisecond)()
	c := New(srv.URL, "k", "w", false, 5*time.Second)
	if _, err := c.PostWrite(context.Background(), "/api/card", map[string]any{}); err != nil {
		t.Fatalf("PostWrite: %v", err)
	}
	if hits != 2 {
		t.Errorf("hits = %d, want 2", hits)
	}
}

// A query that hits the http.Client timeout must NOT be re-submitted.
func TestClient_ClientTimeoutNotRetried(t *testing.T) {
	var hits int32
	block := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		<-block
	}))
	defer func() { close(block); srv.Close() }()
	defer SetRetryTuningForTests(3, time.Millisecond)()
	c := New(srv.URL, "k", "", false, 50*time.Millisecond)
	_, err := c.PostQuery(context.Background(), "/api/dataset", map[string]any{})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Kind() != "timeout" {
		t.Fatalf("want timeout APIError, got %T %v", err, err)
	}
	if n := atomic.LoadInt32(&hits); n != 1 {
		t.Errorf("timed-out query was re-submitted: %d requests", n)
	}
}

// A write POST hitting connection-reset after send must not be retried;
// a GET is.
func TestClient_TransportErrorRetryByMethod(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		hj, _ := w.(http.Hijacker)
		conn, _, _ := hj.Hijack()
		conn.Close() // reset before any response
	}))
	defer srv.Close()
	defer SetRetryTuningForTests(2, time.Millisecond)()
	c := New(srv.URL, "k", "w", false, 5*time.Second)

	_, _ = c.PostWrite(context.Background(), "/api/card", map[string]any{})
	if n := atomic.LoadInt32(&hits); n != 1 {
		t.Errorf("write POST retried after transport error: %d", n)
	}
	atomic.StoreInt32(&hits, 0)
	_, _ = c.Get(context.Background(), "/api/card/1", nil)
	if n := atomic.LoadInt32(&hits); n != 3 {
		t.Errorf("GET should retry to 1+2 attempts, got %d", n)
	}
	atomic.StoreInt32(&hits, 0)
	_, _ = c.PostQuery(context.Background(), "/api/dataset", map[string]any{})
	if n := atomic.LoadInt32(&hits); n != 3 {
		t.Errorf("read-only POST should retry, got %d", n)
	}
}

// TestClient_PutWriteSentExactlyOnce pins that PutWrite is never retried.
// The one PUT in mbx (dashboards add-card) replaces a dashboard's whole
// dashcards array with a body built from an earlier GET; the client used to
// treat PUT as idempotent and re-send the identical body after a backoff on
// 5xx, on a transport error and on 429 — deleting any card added to the
// dashboard during the wait. Every failure mode must reach the server once.
func TestClient_PutWriteSentExactlyOnce(t *testing.T) {
	cases := []struct {
		name     string
		handler  func(w http.ResponseWriter, r *http.Request)
		wantKind string
	}{
		{"502", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusBadGateway) }, "server_error"},
		{"503", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }, "server_error"},
		{"504", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusGatewayTimeout) }, "server_error"},
		{"429", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusTooManyRequests) }, "rate_limited"},
		{"429 with Retry-After", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
		}, "rate_limited"},
		{"dropped connection", func(w http.ResponseWriter, r *http.Request) {
			hj, _ := w.(http.Hijacker)
			conn, _, _ := hj.Hijack()
			conn.Close() // reset before any response
		}, "network"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var hits int32
			var gotKey atomic.Value
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				atomic.AddInt32(&hits, 1)
				gotKey.Store(r.Header.Get("X-API-Key"))
				tc.handler(w, r)
			}))
			defer srv.Close()
			defer SetRetryTuningForTests(3, time.Millisecond)()
			c := New(srv.URL, "read-key", "write-key", false, 5*time.Second)

			_, err := c.PutWrite(context.Background(), "/api/dashboard/42", map[string]any{"dashcards": []any{}})
			if err == nil {
				t.Fatal("want error")
			}
			if n := atomic.LoadInt32(&hits); n != 1 {
				t.Errorf("PutWrite must be sent exactly once, server saw %d requests", n)
			}
			if k, _ := gotKey.Load().(string); k != "write-key" {
				t.Errorf("PutWrite must use the write key, got %q", k)
			}
			var apiErr *APIError
			if !errors.As(err, &apiErr) {
				t.Fatalf("want *APIError in the chain, got %T: %v", err, err)
			}
			if tc.wantKind == "network" {
				// A reset connection surfaces as EOF or ECONNRESET depending
				// on timing; what matters here is that it is a transport
				// error (StatusCode 0), not which one.
				if apiErr.StatusCode != 0 {
					t.Errorf("StatusCode = %d, want 0 (transport error)", apiErr.StatusCode)
				}
			} else if apiErr.Kind() != tc.wantKind {
				t.Errorf("Kind() = %q, want %q", apiErr.Kind(), tc.wantKind)
			}
		})
	}
}

// --- redirects: followed only on the same origin and with the same method ---

// redirectTo answers every request with status and a Location of target+path.
func redirectTo(status int, target string, hits *int32) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(hits, 1)
		w.Header().Set("Location", target+r.URL.Path)
		w.WriteHeader(status)
	}
}

// keyRecorder counts requests and remembers the X-API-Key and body of each.
type keyRecorder struct {
	hits   int32
	keys   []string
	bodies []string
}

func (k *keyRecorder) handler(w http.ResponseWriter, r *http.Request) {
	atomic.AddInt32(&k.hits, 1)
	b, _ := io.ReadAll(r.Body)
	k.keys = append(k.keys, r.Header.Get("X-API-Key"))
	k.bodies = append(k.bodies, string(b))
	_, _ = w.Write([]byte(`{"ok":true}`))
}

// TestClient_CrossOriginRedirectRefused pins that a redirect leaving the
// configured origin is not followed. net/http re-sends custom headers on a
// redirect, so before this the X-API-Key (read or write) and, on a 307/308,
// the request body went to whatever host the Location header named. The
// second server here is a different port ("other port") or a different
// hostname ("other host") — reachable either way, so "never contacted" is a
// real observation, not an unreachable address.
func TestClient_CrossOriginRedirectRefused(t *testing.T) {
	calls := map[string]func(c *Client) error{
		"GET": func(c *Client) error { _, e := c.Get(context.Background(), "/api/card/1", nil); return e },
		"PostQuery": func(c *Client) error {
			_, e := c.PostQuery(context.Background(), "/api/dataset", map[string]any{"q": "secret"})
			return e
		},
		"PostWrite": func(c *Client) error {
			_, e := c.PostWrite(context.Background(), "/api/card", map[string]any{"q": "secret"})
			return e
		},
		"PutWrite": func(c *Client) error {
			_, e := c.PutWrite(context.Background(), "/api/dashboard/1", map[string]any{"q": "secret"})
			return e
		},
		"PostStream": func(c *Client) error {
			rc, e := c.PostStream(context.Background(), "/api/dataset/csv", map[string]any{"q": "secret"})
			if e == nil {
				rc.Close()
			}
			return e
		},
	}
	for _, origin := range []string{"other port", "other host"} {
		for _, status := range []int{http.StatusFound, http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
			for name, call := range calls {
				t.Run(fmt.Sprintf("%s/%d/%s", origin, status, name), func(t *testing.T) {
					var other keyRecorder
					otherSrv := httptest.NewServer(http.HandlerFunc(other.handler))
					defer otherSrv.Close()
					target := otherSrv.URL
					if origin == "other host" {
						target = strings.Replace(target, "127.0.0.1", "localhost", 1)
					}
					var firstHits int32
					srv := httptest.NewServer(redirectTo(status, target, &firstHits))
					defer srv.Close()
					defer SetRetryTuningForTests(3, time.Millisecond)()
					c := New(srv.URL, "read-key", "write-key", false, 5*time.Second)

					err := call(c)
					var rr *RedirectRefusedError
					if !errors.As(err, &rr) {
						t.Fatalf("want *RedirectRefusedError, got %T: %v", err, err)
					}
					if n := atomic.LoadInt32(&other.hits); n != 0 {
						t.Errorf("the redirect target must never be contacted, it saw %d request(s) with keys %q bodies %q", n, other.keys, other.bodies)
					}
					if n := atomic.LoadInt32(&firstHits); n != 1 {
						t.Errorf("a refused redirect must not be retried: %d requests", n)
					}
					if rr.Kind() != "redirect_refused" || rr.ExitCode() != 1 {
						t.Errorf("Kind()/ExitCode() = %q/%d, want redirect_refused/1", rr.Kind(), rr.ExitCode())
					}
					var apiErr *APIError
					if errors.As(err, &apiErr) {
						t.Errorf("a refused redirect must not be classified as a transport error, got %v", apiErr)
					}
					targetHost := strings.TrimPrefix(target, "http://")
					for _, want := range []string{targetHost, "final location"} {
						if !strings.Contains(err.Error(), want) {
							t.Errorf("error should contain %q, got: %v", want, err)
						}
					}
				})
			}
		}
	}
}

// TestClient_HTTPSToHTTPRedirectRefused pins the downgrade case: same idea,
// but the target is plaintext — the key would have crossed the network in
// the clear.
func TestClient_HTTPSToHTTPRedirectRefused(t *testing.T) {
	var plain keyRecorder
	plainSrv := httptest.NewServer(http.HandlerFunc(plain.handler))
	defer plainSrv.Close()

	var firstHits int32
	srv := httptest.NewTLSServer(redirectTo(http.StatusFound, plainSrv.URL, &firstHits))
	defer srv.Close()
	defer SetRetryTuningForTests(3, time.Millisecond)()

	c := New(srv.URL, "read-key", "write-key", false, 5*time.Second)
	// Trust the test server's certificate; the redirect policy lives on the
	// http.Client, not the transport, so it stays in force.
	c.http.Transport = srv.Client().Transport

	_, err := c.Get(context.Background(), "/api/user/current", nil)
	var rr *RedirectRefusedError
	if !errors.As(err, &rr) {
		t.Fatalf("want *RedirectRefusedError, got %T: %v", err, err)
	}
	if n := atomic.LoadInt32(&plain.hits); n != 0 {
		t.Errorf("the http:// target must never be contacted, it saw %d request(s) with keys %q", n, plain.keys)
	}
	if n := atomic.LoadInt32(&firstHits); n != 1 {
		t.Errorf("a refused redirect must not be retried: %d requests", n)
	}
	if !strings.HasPrefix(rr.Target, "http://") {
		t.Errorf("Target = %q, want the http:// origin", rr.Target)
	}
}

// TestClient_SameOriginRedirectFollowed pins the other half: a redirect that
// stays on the configured origin and keeps the method is followed, key and
// (for a 307) body included.
func TestClient_SameOriginRedirectFollowed(t *testing.T) {
	var final keyRecorder
	mux := http.NewServeMux()
	mux.HandleFunc("/old", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/new", http.StatusFound)
	})
	mux.HandleFunc("/old-abs", func(w http.ResponseWriter, r *http.Request) {
		// Absolute Location naming the same origin.
		http.Redirect(w, r, "http://"+r.Host+"/new", http.StatusMovedPermanently)
	})
	mux.HandleFunc("/old-307", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/new", http.StatusTemporaryRedirect)
	})
	mux.HandleFunc("/new", final.handler)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	c := New(srv.URL, "read-key", "write-key", false, 5*time.Second)

	for _, path := range []string{"/old", "/old-abs"} {
		body, err := c.Get(context.Background(), path, nil)
		if err != nil {
			t.Fatalf("GET %s: a same-origin redirect must be followed: %v", path, err)
		}
		if string(body) != `{"ok":true}` {
			t.Errorf("GET %s body = %s", path, body)
		}
	}
	if _, err := c.PostQuery(context.Background(), "/old-307", map[string]any{"q": 1}); err != nil {
		t.Fatalf("POST /old-307: a same-origin 307 keeps the method and must be followed: %v", err)
	}
	if n := atomic.LoadInt32(&final.hits); n != 3 {
		t.Fatalf("final handler hits = %d, want 3", n)
	}
	for i, k := range final.keys {
		if k != "read-key" {
			t.Errorf("request %d reached /new with key %q, want read-key", i, k)
		}
	}
	if final.bodies[2] != `{"q":1}` {
		t.Errorf("307 must re-send the body, /new got %q", final.bodies[2])
	}
}

// TestClient_MethodChangingRedirectRefused pins the second refusal rule.
// net/http turns a POST/PUT that is answered 301/302/303 into a body-less
// GET of the new location; the 200 that GET gets (a login page, typically)
// would come back as the "result" of a write or query that was never
// carried out. Same origin or not, that redirect is refused.
func TestClient_MethodChangingRedirectRefused(t *testing.T) {
	var final keyRecorder
	var firstHits int32
	mux := http.NewServeMux()
	mux.HandleFunc("/api/dashboard/42", func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&firstHits, 1)
		http.Redirect(w, r, "/auth/login", http.StatusFound)
	})
	mux.HandleFunc("/auth/login", final.handler)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	defer SetRetryTuningForTests(3, time.Millisecond)()
	c := New(srv.URL, "read-key", "write-key", false, 5*time.Second)

	_, err := c.PutWrite(context.Background(), "/api/dashboard/42", map[string]any{"dashcards": []any{}})
	var rr *RedirectRefusedError
	if !errors.As(err, &rr) {
		t.Fatalf("want *RedirectRefusedError, got %T: %v", err, err)
	}
	if rr.MethodChanged != http.MethodGet {
		t.Errorf("MethodChanged = %q, want GET", rr.MethodChanged)
	}
	if n := atomic.LoadInt32(&final.hits); n != 0 {
		t.Errorf("the rewritten GET must not be sent, /auth/login saw %d request(s)", n)
	}
	if n := atomic.LoadInt32(&firstHits); n != 1 {
		t.Errorf("the PUT must be sent exactly once, got %d", n)
	}
}

// --- PostStream: an HTML page is not export data ---

// TestClient_PostStream_HTMLIsUnexpectedResponse pins that a 2xx response
// with Content-Type text/html (an SSO or proxy login page answering in
// Metabase's place) is an error, not a stream: it used to be handed to the
// caller, which wrote the markup to stdout as "CSV" and exited 0.
func TestClient_PostStream_HTMLIsUnexpectedResponse(t *testing.T) {
	page := "<!DOCTYPE html>\n<html>\n  <head><title>Sign in</title></head>\n<body>" + strings.Repeat("<p>filler</p>", 200) + "</body></html>"
	for _, ct := range []string{"text/html", "text/html; charset=utf-8", "Text/HTML;charset=UTF-8"} {
		t.Run(ct, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", ct)
				_, _ = w.Write([]byte(page))
			}))
			defer srv.Close()
			c := New(srv.URL, "k", "", false, 5*time.Second)

			rc, err := c.PostStream(context.Background(), "/api/dataset/csv", map[string]any{"q": 1})
			if rc != nil {
				rc.Close()
				t.Error("an HTML response must not be returned as a stream")
			}
			var ur *UnexpectedResponseError
			if !errors.As(err, &ur) {
				t.Fatalf("want *UnexpectedResponseError, got %T: %v", err, err)
			}
			if ur.Kind() != "unexpected_response" || ur.ExitCode() != 1 {
				t.Errorf("Kind()/ExitCode() = %q/%d, want unexpected_response/1", ur.Kind(), ur.ExitCode())
			}
			if !strings.Contains(err.Error(), "<title>Sign in</title>") {
				t.Errorf("error should carry a snippet of the body, got: %v", err)
			}
			if len(ur.Snippet) > htmlSnippetBytes {
				t.Errorf("snippet is %d bytes, want at most %d", len(ur.Snippet), htmlSnippetBytes)
			}
		})
	}
}

// TestClient_PostStream_NonHTMLStillStreams pins that the HTML check does
// not touch real export data, whatever its Content-Type (or lack of one).
func TestClient_PostStream_NonHTMLStillStreams(t *testing.T) {
	for _, ct := range []string{"text/csv", "application/json", "application/octet-stream", ""} {
		t.Run(ct, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				// Set explicitly (even to nothing) so net/http does not
				// sniff one from the body.
				w.Header()["Content-Type"] = nil
				if ct != "" {
					w.Header().Set("Content-Type", ct)
				}
				_, _ = w.Write([]byte("a,b\n1,2\n"))
			}))
			defer srv.Close()
			c := New(srv.URL, "k", "", false, 5*time.Second)

			rc, err := c.PostStream(context.Background(), "/api/dataset/csv", map[string]any{"q": 1})
			if err != nil {
				t.Fatalf("PostStream: %v", err)
			}
			defer rc.Close()
			got, _ := io.ReadAll(rc)
			if string(got) != "a,b\n1,2\n" {
				t.Errorf("stream = %q", got)
			}
		})
	}
}

func TestClient_DryRunChokepoint(t *testing.T) {
	var methods []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		methods = append(methods, r.Method+" "+r.URL.Path)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	c := New(srv.URL, "k", "w", false, 5*time.Second)
	c.SetDryRun(true)
	ctx := context.Background()
	for name, call := range map[string]func() error{
		"Post":      func() error { _, e := c.Post(ctx, "/api/x", map[string]any{}); return e },
		"PostWrite": func() error { _, e := c.PostWrite(ctx, "/api/x", map[string]any{}); return e },
		"PutWrite":  func() error { _, e := c.PutWrite(ctx, "/api/x", map[string]any{}); return e },
	} {
		if err := call(); !errors.Is(err, ErrDryRun) {
			t.Errorf("%s under dry-run: want ErrDryRun, got %v", name, err)
		}
	}
	if len(methods) != 0 {
		t.Fatalf("dry-run sent requests: %v", methods)
	}
	if _, err := c.Get(ctx, "/api/x", nil); err != nil {
		t.Errorf("Get must work under dry-run: %v", err)
	}
	if _, err := c.PostQuery(ctx, "/api/dataset", map[string]any{}); err != nil {
		t.Errorf("PostQuery must work under dry-run: %v", err)
	}
	if len(methods) != 2 {
		t.Errorf("reads should reach server: %v", methods)
	}
}
