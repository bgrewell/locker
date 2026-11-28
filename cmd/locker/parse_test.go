package main

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestParsePositiveDuration(t *testing.T) {
	tests := []struct {
		name    string
		value   string
		want    time.Duration
		wantErr string
	}{
		{name: "empty means unset", value: "", want: 0},
		{name: "blank means unset", value: "  ", want: 0},
		{name: "minutes", value: "45m", want: 45 * time.Minute},
		{name: "compound", value: "1h30m", want: 90 * time.Minute},
		{name: "surrounding space", value: " 2h ", want: 2 * time.Hour},
		{name: "smallest positive", value: "1ns", want: time.Nanosecond},
		{name: "words", value: "1 hour", wantErr: `invalid --time-unlock value "1 hour"`},
		{name: "bare number", value: "90", wantErr: "use a duration"},
		{name: "zero", value: "0s", wantErr: "must be positive"},
		{name: "negative", value: "-1m", wantErr: "must be positive"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parsePositiveDuration("time-unlock", tt.value)
			checkUsageErr(t, err, tt.wantErr)
			if got != tt.want {
				t.Errorf("parsePositiveDuration(%q) = %v, want %v", tt.value, got, tt.want)
			}
		})
	}
}

func TestParseUntil(t *testing.T) {
	berlin := time.FixedZone("CEST", 2*60*60)
	now := time.Date(2026, 5, 1, 13, 0, 0, 0, time.UTC)
	nowBerlin := now.In(berlin) // 15:00 local

	tests := []struct {
		name    string
		value   string
		now     time.Time
		want    time.Time
		wantErr string
	}{
		{name: "later today", value: "15:30", now: now, want: time.Date(2026, 5, 1, 15, 30, 0, 0, time.UTC)},
		{name: "single digit hour", value: "9:05", now: now, want: time.Date(2026, 5, 2, 9, 5, 0, 0, time.UTC)},
		{name: "earlier means tomorrow", value: "12:59", now: now, want: time.Date(2026, 5, 2, 12, 59, 0, 0, time.UTC)},
		{name: "exactly now means tomorrow", value: "13:00", now: now, want: time.Date(2026, 5, 2, 13, 0, 0, 0, time.UTC)},
		{name: "midnight", value: "00:00", now: now, want: time.Date(2026, 5, 2, 0, 0, 0, 0, time.UTC)},
		{name: "end of month rolls over", value: "08:00", now: time.Date(2026, 4, 30, 22, 0, 0, 0, time.UTC),
			want: time.Date(2026, 5, 1, 8, 0, 0, 0, time.UTC)},
		{name: "uses the local zone", value: "16:00", now: nowBerlin, want: time.Date(2026, 5, 1, 16, 0, 0, 0, berlin)},
		{name: "rfc3339", value: "2026-05-03T10:00:00+02:00", now: now, want: time.Date(2026, 5, 3, 8, 0, 0, 0, time.UTC)},
		{name: "rfc3339 past", value: "2026-05-01T12:00:00Z", now: now, wantErr: "in the past"},
		{name: "rfc3339 now", value: "2026-05-01T13:00:00Z", now: now, wantErr: "in the past"},
		{name: "hour out of range", value: "24:00", now: now, wantErr: `invalid --until value "24:00"`},
		{name: "minute out of range", value: "12:60", now: now, wantErr: "use HH:MM"},
		{name: "seconds not accepted", value: "12:00:00", now: now, wantErr: "use HH:MM"},
		{name: "garbage", value: "tomorrow", now: now, wantErr: "use HH:MM"},
		{name: "empty", value: "", now: now, wantErr: "use HH:MM"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseUntil(tt.value, tt.now)
			checkUsageErr(t, err, tt.wantErr)
			if !got.Equal(tt.want) {
				t.Errorf("parseUntil(%q) = %v, want %v", tt.value, got, tt.want)
			}
		})
	}
}

func TestSplitList(t *testing.T) {
	tests := []struct {
		name   string
		values []string
		want   []string
	}{
		{name: "nil", values: nil, want: nil},
		{name: "empty string", values: []string{""}, want: nil},
		{name: "only commas and spaces", values: []string{" , ,, "}, want: nil},
		{name: "single", values: []string{"tom"}, want: []string{"tom"}},
		{name: "comma separated with spaces", values: []string{"tom, jerry ,bob"}, want: []string{"tom", "jerry", "bob"}},
		{name: "trailing comma", values: []string{"tom,"}, want: []string{"tom"}},
		{name: "repeated flags", values: []string{"tom", "jerry,bob"}, want: []string{"tom", "jerry", "bob"}},
		{name: "duplicates dropped", values: []string{"tom,tom", "tom"}, want: []string{"tom"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := splitList(tt.values); !slices.Equal(got, tt.want) {
				t.Errorf("splitList(%q) = %q, want %q", tt.values, got, tt.want)
			}
		})
	}
}

// checkUsageErr fails the test unless err is nil when wantErr is empty, or is a usageError containing wantErr.
func checkUsageErr(t *testing.T, err error, wantErr string) {
	t.Helper()
	if wantErr == "" {
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		return
	}
	var uerr *usageError
	if !errors.As(err, &uerr) {
		t.Fatalf("error = %v, want a usage error", err)
	}
	if !strings.Contains(err.Error(), wantErr) {
		t.Errorf("error = %q, want it to contain %q", err.Error(), wantErr)
	}
}
