// Package timefmt formats durations and times relative to now in the short, human-readable form used by the
// locker CLI and the login notices, such as "1h 5m", "in 42m" or "2d 3h ago".
package timefmt

import (
	"fmt"
	"math"
	"time"
)

// Duration returns d written with at most two units, largest first: "45s", "42m", "1h 5m", "3d 4h". Smaller
// units are dropped rather than rounded, and seconds are only shown for durations under a minute. A negative
// duration is formatted by its absolute value, and anything under a second is "0s".
func Duration(d time.Duration) string {
	if d < 0 {
		d = -d
		if d < 0 {
			// Negating math.MinInt64 overflows; clamps to the largest duration.
			d = time.Duration(math.MaxInt64)
		}
	}
	days := d / (24 * time.Hour)
	d -= days * 24 * time.Hour
	hours := d / time.Hour
	d -= hours * time.Hour
	minutes := d / time.Minute
	seconds := (d - minutes*time.Minute) / time.Second

	switch {
	case days > 0 && hours > 0:
		return fmt.Sprintf("%dd %dh", days, hours)
	case days > 0:
		return fmt.Sprintf("%dd", days)
	case hours > 0 && minutes > 0:
		return fmt.Sprintf("%dh %dm", hours, minutes)
	case hours > 0:
		return fmt.Sprintf("%dh", hours)
	case minutes > 0:
		return fmt.Sprintf("%dm", minutes)
	default:
		return fmt.Sprintf("%ds", seconds)
	}
}

// Relative describes t relative to now: "in 42m" for a future time, "2h 5m ago" for a past one and "now" when
// they are less than a second apart.
func Relative(t, now time.Time) string {
	d := t.Sub(now)
	switch {
	case d > -time.Second && d < time.Second:
		return "now"
	case d > 0:
		return "in " + Duration(d)
	default:
		return Duration(d) + " ago"
	}
}
