package commands

import (
	"fmt"

	"github.com/nicolasacchi/mbx/internal/aliases"
)

// validationError is a mistake of the caller found before any request: exit 3.
type validationError struct {
	msg string
}

func (e *validationError) Error() string { return e.msg }
func (e *validationError) Kind() string  { return "validation" }
func (e *validationError) ExitCode() int { return 3 }

// validateID admits only a non-negative integer before it is put into a URL:
// anything else is a mistake, such as an alias given for an id, or an attempt to
// reach another path.
func validateID(arg string) (int, error) {
	n, ok := aliases.ParseInt(arg)
	if !ok {
		return 0, &validationError{msg: fmt.Sprintf("invalid id %q: must be a non-negative integer", arg)}
	}
	return n, nil
}
