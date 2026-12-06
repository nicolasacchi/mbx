package commands

// The structured error envelope: one JSON line on stderr per failed command,
// emitted in exactly one place (Execute in root.go) before the human
// "error: ..." line. Agent loops read the line that starts with `{"error":`
// and dispatch on `kind`.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/nicolasacchi/clicore/cierrors"
	"github.com/nicolasacchi/mbx/internal/client"
)

type errorEnvelope struct {
	Kind    string `json:"kind"`
	Message string `json:"message"`
	Table   string `json:"table,omitempty"`
	Column  string `json:"column,omitempty"`
	Hint    string `json:"hint,omitempty"`
	DB      int    `json:"db,omitempty"`
}

// errContext attaches envelope context (the database a request targeted, a
// hint) to an error without changing its type: Unwrap keeps Kind()/ExitCode()
// reachable through errors.As. A hint also shows in the human error line.
type errContext struct {
	err  error
	db   int
	hint string
}

func (e *errContext) Error() string {
	if e.hint != "" {
		return fmt.Sprintf("%v (%s)", e.err, e.hint)
	}
	return e.err.Error()
}

func (e *errContext) Unwrap() error { return e.err }

// withDB records which database a failed request targeted.
func withDB(err error, db int) error {
	if err == nil || db == 0 {
		return err
	}
	return &errContext{err: err, db: db}
}

// withHint adds a hint to the envelope and to the human error line.
func withHint(err error, hint string) error {
	if err == nil || hint == "" {
		return err
	}
	return &errContext{err: err, hint: hint}
}

// buildErrorEnvelope classifies any command error, looking through wrap
// chains:
//   - *queryError: its kind, message, table, column, hint and db.
//   - *cierrors.APIError (the confirm gate's write_locked refusal): its Kind,
//     Detail and Hint fields.
//   - anything with a Kind() method (*client.APIError, the config package's
//     typed errors, *validationError), plus the sandbox hint for a network
//     failure.
//   - everything else: client_error.
//
// errContext wrappers fill in db and hint where the error itself has none.
func buildErrorEnvelope(err error) errorEnvelope {
	env := errorEnvelope{Kind: "client_error", Message: err.Error()}

	var qe *queryError
	var ce *cierrors.APIError
	var kinded interface{ Kind() string }
	switch {
	case errors.As(err, &qe):
		env = errorEnvelope{Kind: qe.Kind, Message: qe.Message, Table: qe.Table, Column: qe.Column, Hint: qe.Hint, DB: qe.DB}
	case errors.As(err, &ce):
		env.Kind = ce.Kind
		if env.Kind == "" {
			env.Kind = cierrors.KindForStatus(ce.Status)
		}
		if ce.Detail != "" {
			env.Message = ce.Detail
		}
		env.Hint = ce.Hint
	case errors.As(err, &kinded):
		env.Kind = kinded.Kind()
		if env.Kind == "network" {
			var apiErr *client.APIError
			if errors.As(err, &apiErr) {
				env.Hint = networkFailureHint(apiErr.URL)
			}
		}
	}

	for e := err; e != nil; e = errors.Unwrap(e) {
		ec, ok := e.(*errContext)
		if !ok {
			continue
		}
		if env.DB == 0 {
			env.DB = ec.db
		}
		if env.Hint == "" {
			env.Hint = ec.hint
		}
	}
	return env
}

// writeErrorEnvelope prints err's envelope to w as a single JSON line.
//
// HTML escaping is off: json.Marshal would turn the "<", ">" and "&" of a
// message such as "--url <url>" or a quoted HTML body into six-character
// unicode escapes (backslash, "u003c" and so on), which is valid JSON but
// unreadable in a terminal and for an agent matching on the text. The envelope goes to stderr, never into a page. It is
// still exactly one line: the encoder escapes every newline inside a string
// and ends the document with a single "\n".
func writeErrorEnvelope(w io.Writer, err error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if mErr := enc.Encode(map[string]errorEnvelope{"error": buildErrorEnvelope(err)}); mErr != nil {
		return
	}
	_, _ = w.Write(buf.Bytes())
}
