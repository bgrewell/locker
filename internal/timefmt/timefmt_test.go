package timefmt

import (
	"math"
	"testing"
	"time"
)

func TestDuration(t *testing.T) {
	tests := []struct {
		name string
		d    time.Duration
		want string
	}{
		{name: "zero", d: 0, want: "0s"},
		{name: "sub-second", d: 999 * time.Millisecond, want: "0s"},
		{name: "seconds", d: 45 * time.Second, want: "45s"},
		{name: "minute boundary", d: time.Minute, want: "1m"},
		{name: "minutes drop seconds", d: 42*time.Minute + 59*time.Second, want: "42m"},
		{name: "hour", d: time.Hour, want: "1h"},
		{name: "hours and minutes", d: time.Hour + 5*time.Minute, want: "1h 5m"},
		{name: "day", d: 24 * time.Hour, want: "1d"},
		{name: "days and hours", d: 76*time.Hour + 30*time.Minute, want: "3d 4h"},
		{name: "min int64 clamps", d: time.Duration(math.MinInt64), want: "106751d 23h"},
		{name: "negative", d: -90 * time.Minute, want: "1h 30m"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Duration(tt.d); got != tt.want {
				t.Errorf("Duration(%v) = %q, want %q", tt.d, got, tt.want)
			}
		})
	}
}

func TestRelative(t *testing.T) {
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name string
		t    time.Time
		want string
	}{
		{name: "same", t: now, want: "now"},
		{name: "just after", t: now.Add(500 * time.Millisecond), want: "now"},
		{name: "just before", t: now.Add(-500 * time.Millisecond), want: "now"},
		{name: "future", t: now.Add(42 * time.Minute), want: "in 42m"},
		{name: "past", t: now.Add(-2*time.Hour - 5*time.Minute), want: "2h 5m ago"},
		{name: "one second ahead", t: now.Add(time.Second), want: "in 1s"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Relative(tt.t, now); got != tt.want {
				t.Errorf("Relative() = %q, want %q", got, tt.want)
			}
		})
	}
}
