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
	exitPermission  = 5
)

// errUnavailable is wrapped by errors that mean lockerd could not be reached.
var errUnavailable = errors.New("cannot reach lockerd")

// errPermission is wrapped by errors that mean the caller may not use lockerd or perform the request.
var errPermission = errors.New("permission denied")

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

// exitCodeFor returns the exit code for err: exitOK for nil, exitUsage for a usageError, exitPermission when the
// caller may not connect or perform the request, exitUnavailable when lockerd could not be reached and exitFailed
// for anything else.
func exitCodeFor(err error) int {
	if err == nil {
		return exitOK
	}
	var uerr *usageError
	if errors.As(err, &uerr) {
		return exitUsage
	}
	if errors.Is(err, errPermission) {
		return exitPermission
	}
	if errors.Is(err, errUnavailable) {
		return exitUnavailable
	}
	return exitFailed
}

// rpcError describes a failed call to lockerd. The message from a gRPC status is used without the "rpc error:
// code = ..." decoration; an Unavailable status is wrapped in errUnavailable, and an Unauthenticated or
// PermissionDenied status in errPermission.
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
	case codes.PermissionDenied:
		return fmt.Errorf("%s: %w: %s", action, errPermission, s.Message())
	case codes.Unauthenticated:
		return fmt.Errorf("%s: %w: lockerd could not identify you (%s); connect through %s",
			action, errPermission, s.Message(), defaultSocket)
	default:
		return fmt.Errorf("%s: %s", action, s.Message())
	}
}
