package main

import (
	"errors"
	"fmt"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Exit codes. They are documented in exitCodeHelp.
const (
	exitOK          = 0
	exitLocked      = 1
	exitUsage       = 2
	exitFailed      = 3
	exitUnavailable = 4
)

// errUnavailable is wrapped by errors that mean lockerd could not be reached.
var errUnavailable = errors.New("cannot reach lockerd")

// usageError reports invalid command-line input that the flag parser cannot catch, such as a malformed duration.
type usageError struct {
	msg string
}

// Error returns the message describing the invalid input.
func (e *usageError) Error() string { return e.msg }

// usagef returns a usageError with a formatted message.
func usagef(format string, args ...any) error {
	return &usageError{msg: fmt.Sprintf(format, args...)}
}

// exitCodeFor returns the exit code for err: exitOK for nil, exitUsage for a usageError, exitUnavailable when
// lockerd could not be reached and exitFailed for anything else.
func exitCodeFor(err error) int {
	if err == nil {
		return exitOK
	}
	var uerr *usageError
	if errors.As(err, &uerr) {
		return exitUsage
	}
	if errors.Is(err, errUnavailable) {
		return exitUnavailable
	}
	return exitFailed
}

// rpcError describes a failed call to lockerd. The message from a gRPC status is used without the "rpc error:
// code = ..." decoration; an Unavailable status is wrapped in errUnavailable.
func rpcError(action string, err error) error {
	s, ok := status.FromError(err)
	if !ok {
		return fmt.Errorf("%s: %w", action, err)
	}
	switch s.Code() {
	case codes.Unavailable:
		return fmt.Errorf("%s: %w: %s", action, errUnavailable, s.Message())
	case codes.DeadlineExceeded:
		return fmt.Errorf("%s: lockerd did not answer in time", action)
	default:
		return fmt.Errorf("%s: %s", action, s.Message())
	}
}
