package main

import (
	"bufio"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
)

// sessionLookup returns the login session of the user running the CLI. getSessionStatus is the production
// implementation; tests inject a fake.
type sessionLookup func() (sessionID, tty, userName string, uid int, err error)

// getSessionStatus invokes "loginctl session-status --no-pager" and parses its output.
// It returns the session ID, TTY, username, and UID.
func getSessionStatus() (sessionID, tty, userName string, uid int, err error) {
	cmd := exec.Command("/usr/bin/loginctl", "session-status", "--no-pager")
	output, err := cmd.Output()
	if err != nil {
		return "", "", "", 0, fmt.Errorf("failed to execute loginctl: %w", err)
	}

	scanner := bufio.NewScanner(strings.NewReader(string(output)))
	firstLineFound := false
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		// The first non-empty line should look like: "240 - ben (1001)"
		if !firstLineFound {
			firstLineFound = true
			// Split on the hyphen.
			parts := strings.SplitN(line, "-", 2)
			if len(parts) < 2 {
				return "", "", "", 0, errors.New("unexpected format in session-status output (first line)")
			}
			sessionID = strings.TrimSpace(parts[0])
			// The remainder should contain the username and UID.
			rest := strings.TrimSpace(parts[1]) // e.g., "ben (1001)"
			// Use a regular expression to extract the username and UID.
			re := regexp.MustCompile(`^(.+)\s+\((\d+)\)$`)
			matches := re.FindStringSubmatch(rest)
			if len(matches) != 3 {
				return "", "", "", 0, errors.New("could not parse username and UID from session-status output")
			}
			userName = strings.TrimSpace(matches[1])
			uid, err = strconv.Atoi(matches[2])
			if err != nil {
				return "", "", "", 0, fmt.Errorf("invalid UID in session-status output: %w", err)
			}
			continue
		}

		// Look for the TTY line.
		if strings.HasPrefix(line, "TTY:") {
			// Line example: "TTY: pts/4"
			tty = strings.TrimSpace(strings.TrimPrefix(line, "TTY:"))
			break
		}
	}
	if err := scanner.Err(); err != nil {
		return "", "", "", 0, fmt.Errorf("error reading loginctl output: %w", err)
	}
	if sessionID == "" || tty == "" || userName == "" {
		return "", "", "", 0, errors.New("incomplete session-status information")
	}
	return sessionID, tty, userName, uid, nil
}
