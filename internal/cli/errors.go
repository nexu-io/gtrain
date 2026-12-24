package cli

import (
	"errors"
	"fmt"

	"github.com/nexu-io/gtrain/internal/model"
)

// ExitError ends a command with a specific exit code. Msg, when set, is
// printed to stderr as "<prog> error: <msg>".
type ExitError struct {
	Code int
	Msg  string
}

func (e *ExitError) Error() string {
	if e.Msg == "" {
		return fmt.Sprintf("exit %d", e.Code)
	}
	return e.Msg
}

// Failf reports an operation failure (exit 1).
func Failf(format string, args ...any) error {
	return &ExitError{model.ExitFail, fmt.Sprintf(format, args...)}
}

// Refusef refuses to act (legacy-managed object, missing identity for an
// override, a command not implemented yet): exit 64.
func Refusef(format string, args ...any) error {
	return &ExitError{model.ExitUsage, fmt.Sprintf(format, args...)}
}

// Usagef is a usage error: the usage line and the message, exit 64.
func Usagef(format string, args ...any) error { return usagef(format, args...) }

// Exit ends the command with code and no message (the command printed its
// own output, e.g. a verdict).
func Exit(code int) error {
	if code == 0 {
		return nil
	}
	return &ExitError{Code: code}
}

// ErrNotImplemented is what the command stubs return (exit 64).
var ErrNotImplemented = errors.New("not implemented yet")

// exitCode maps a command error to the process exit code and the message.
func exitCode(err error) (int, string) {
	var ee *ExitError
	var ue *UsageError
	switch {
	case err == nil:
		return model.ExitOK, ""
	case errors.As(err, &ue):
		return model.ExitUsage, ue.Msg
	case errors.Is(err, ErrNotImplemented):
		return model.ExitUsage, err.Error()
	case errors.As(err, &ee):
		return ee.Code, ee.Msg
	}
	return model.ExitFail, err.Error()
}
