package session

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// ErrAmbiguousSession is returned (wrapped, together with ErrNoSession) by UserSession when the user has no
// display session and more than one open session, so none can be chosen.
var ErrAmbiguousSession = errors.New("several login sessions, none of them primary")

// UserSession returns the login session that stands for user uid when the caller's own process is not in one, as
// happens in terminals started by GNOME or KDE, in tmux or screen under the user manager, and with
// systemd-run --user:
//
//   - the user's display (primary) session, as logind reports it, if there is one;
//   - otherwise the user's only session that is not closing.
//
// It returns an error wrapping ErrNoSession when logind knows no session for the user, all of them are closing or
// several are open and none is primary (then the error also wraps ErrAmbiguousSession). The chosen session must
// still be checked with Query by the caller.
func (c *Checker) UserSession(ctx context.Context, uid uint32) (string, error) {
	key := strconv.FormatUint(uint64(uid), 10)
	qctx, cancel := context.WithTimeout(ctx, c.timeout)
	stdout, stderr, err := c.run(qctx, c.loginctl, "show-user", "--no-pager", "-p", "Display", "-p", "Sessions", "--", key)
	cancel()
	if err != nil {
		msg := strings.TrimSpace(string(stderr))
		if isNoUser(msg) {
			return "", fmt.Errorf("%w: uid %d has no login session", ErrNoSession, uid)
		}
		if msg != "" {
			return "", fmt.Errorf("loginctl show-user %s: %w: %s", key, err, msg)
		}
		return "", fmt.Errorf("loginctl show-user %s: %w", key, err)
	}

	var display string
	var sessions []string
	for _, line := range strings.Split(string(stdout), "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		switch k {
		case "Display":
			display = strings.TrimSpace(v)
		case "Sessions":
			sessions = strings.Fields(v)
		}
	}
	if display != "" && ValidateSessionID(display) == nil {
		return display, nil
	}

	var open []string
	for _, id := range sessions {
		if ValidateSessionID(id) != nil {
			continue
		}
		info, err := c.Query(ctx, id)
		if err != nil {
			if errors.Is(err, ErrSessionNotFound) {
				continue
			}
			return "", err
		}
		if info.State != "closing" {
			open = append(open, id)
		}
	}
	switch len(open) {
	case 0:
		return "", fmt.Errorf("%w: uid %d has no open login session", ErrNoSession, uid)
	case 1:
		return open[0], nil
	default:
		return "", fmt.Errorf("%w: %w: uid %d has sessions %s", ErrNoSession, ErrAmbiguousSession, uid,
			strings.Join(open, ", "))
	}
}

// isNoUser reports whether a loginctl error message says that the user has no sessions.
func isNoUser(msg string) bool {
	return strings.Contains(msg, "is not logged in") || strings.Contains(msg, "org.freedesktop.login1.NoSuchUser") ||
		strings.HasPrefix(msg, "Failed to look up user")
}
