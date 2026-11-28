package main

import (
	"regexp"
	"strconv"
	"strings"
	"time"
)

// clockPattern matches a wall-clock time given as H:MM or HH:MM.
var clockPattern = regexp.MustCompile(`^([01]?[0-9]|2[0-3]):([0-5][0-9])$`)

// parsePositiveDuration parses value, given for the flag named flag, as a Go duration such as "90m" or "1h30m".
// An empty value means "not set" and yields zero. A malformed, zero or negative duration is a usageError.
func parsePositiveDuration(flag, value string) (time.Duration, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(value)
	if err != nil {
		return 0, usagef("invalid --%s value %q: use a duration such as 45m, 2h or 1h30m", flag, value)
	}
	if d <= 0 {
		return 0, usagef("invalid --%s value %q: the duration must be positive", flag, value)
	}
	return d, nil
}

// parseUntil parses the --until value relative to now. It accepts an RFC 3339 timestamp, which must be in the
// future, or a wall-clock time HH:MM in now's location, which means its next occurrence: later today, or tomorrow
// if that time has already passed today.
func parseUntil(value string, now time.Time) (time.Time, error) {
	value = strings.TrimSpace(value)
	if m := clockPattern.FindStringSubmatch(value); m != nil {
		hour, _ := strconv.Atoi(m[1])   // The pattern guarantees one or two digits.
		minute, _ := strconv.Atoi(m[2]) // The pattern guarantees two digits.
		t := time.Date(now.Year(), now.Month(), now.Day(), hour, minute, 0, 0, now.Location())
		if !t.After(now) {
			t = time.Date(now.Year(), now.Month(), now.Day()+1, hour, minute, 0, 0, now.Location())
		}
		return t, nil
	}
	t, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return time.Time{}, usagef("invalid --until value %q: use HH:MM (24-hour clock) or an RFC 3339 time "+
			"such as 2026-05-01T17:30:00+02:00", value)
	}
	if !t.After(now) {
		return time.Time{}, usagef("invalid --until value %q: the time is in the past", value)
	}
	return t, nil
}

// splitList flattens values, each of which may hold several comma-separated names, into a list of names. Names
// are trimmed, and empty names and repeats are dropped. It returns nil when no names remain.
func splitList(values []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, v := range values {
		for _, name := range strings.Split(v, ",") {
			name = strings.TrimSpace(name)
			if name == "" || seen[name] {
				continue
			}
			seen[name] = true
			out = append(out, name)
		}
	}
	return out
}
