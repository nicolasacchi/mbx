package client

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"syscall"
	"time"

	"github.com/nicolasacchi/clicore/cierrors"
)

// APIError is returned for non-2xx Metabase responses and for transport failures
// that got no answer (dial, DNS, TLS, timeout). Those have StatusCode 0, which
// Metabase itself never sends.
type APIError struct {
	StatusCode int
	Method     string
	URL        string
	Body       string
	// Cause holds the underlying transport error for StatusCode == 0.
	Cause error
	// Timeout is the client's --timeout when that is what ended the request;
	// zero for every other failure, including a caller's own deadline.
	Timeout time.Duration
	// Write marks a request that may have changed server state.
	Write bool
}

func (e *APIError) Error() string {
	if e.Timeout > 0 {
		if e.Write {
			return fmt.Sprintf("%s %s: no complete answer within %s; the request was not retried and may have been applied: check before sending it again (%v)", e.Method, e.URL, e.Timeout, e.Cause)
		}
		return fmt.Sprintf("%s %s: no complete answer within %s; the request was not retried: narrow the query or raise --timeout (%v)", e.Method, e.URL, e.Timeout, e.Cause)
	}
	if e.StatusCode == 0 {
		if e.Cause != nil {
			return fmt.Sprintf("%s %s: %v", e.Method, e.URL, e.Cause)
		}
		return fmt.Sprintf("%s %s: transport error", e.Method, e.URL)
	}
	body := e.Detail()
	if len(body) > 500 {
		body = body[:500] + "…"
	}
	return fmt.Sprintf("%s %s: %d %s", e.Method, e.URL, e.StatusCode, body)
}

// Unwrap exposes Cause so errors.Is/errors.As reach the underlying
// transport error through this APIError, same as any other %w link.
func (e *APIError) Unwrap() error { return e.Cause }

// Unauthorized reports 401/403.
func (e *APIError) Unauthorized() bool { return e.StatusCode == 401 || e.StatusCode == 403 }

// NotFound reports 404.
func (e *APIError) NotFound() bool { return e.StatusCode == 404 }

// ExitCode uses the exit-code table shared with clicore (auth=2, validation=3,
// not_found=4, rate_limited=5, else 1). main.go reads it.
func (e *APIError) ExitCode() int {
	return cierrors.ExitCodeFor(e.StatusCode, "")
}

// Kind classifies the error for the envelope, so that a caller can decide
// whether to retry: auth_failed, not_found, rate_limited, server_error, timeout,
// network, unknown_column, unknown_table or client_error.
func (e *APIError) Kind() string {
	switch {
	case e.StatusCode == 401, e.StatusCode == 403:
		return "auth_failed"
	case e.StatusCode == 404:
		return "not_found"
	case e.StatusCode == 429:
		return "rate_limited"
	case e.StatusCode >= 500:
		return "server_error"
	case e.StatusCode == 0:
		return classifyTransportErr(e.Cause)
	}
	if missing, ok := ParseMissingName(e.Detail()); ok {
		return missing.Kind
	}
	return "client_error"
}

// classifyTransportErr maps a transport-layer failure to "timeout" or
// "network" — falling back to "client_error" for anything unrecognized
// (kept as the residual, not a catch-all name change, so callers don't
// need a third bucket).
func classifyTransportErr(cause error) string {
	if cause == nil {
		return "client_error"
	}
	if errors.Is(cause, context.DeadlineExceeded) {
		return "timeout"
	}
	var netErr net.Error
	if errors.As(cause, &netErr) && netErr.Timeout() {
		return "timeout"
	}
	if errors.Is(cause, syscall.ECONNREFUSED) {
		return "network"
	}
	var dnsErr *net.DNSError
	if errors.As(cause, &dnsErr) {
		return "network"
	}
	var opErr *net.OpError
	if errors.As(cause, &opErr) {
		return "network"
	}
	var tlsErr tls.RecordHeaderError
	if errors.As(cause, &tlsErr) {
		return "network"
	}
	if errors.Is(cause, io.ErrUnexpectedEOF) {
		// The connection dropped mid-body (io.ReadAll got fewer bytes than
		// Content-Length promised, or the chunked stream ended early) —
		// same "the network, not the server, failed" bucket as a dial
		// error or a reset connection.
		return "network"
	}
	return "client_error"
}
