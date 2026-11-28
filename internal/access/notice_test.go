package access

import (
	"strings"
	"testing"
	"time"
	"unicode"

	"locker/internal/termtext"
)

// assertBox checks that every line of a rendered box has the same display
// width and that no control characters remain.
func assertBox(t *testing.T, rendered string) []string {
	t.Helper()
	lines := strings.Split(strings.Trim(rendered, "\n"), "\n")
	if len(lines) < 3 {
		t.Fatalf("too few lines in box:\n%s", rendered)
	}
	for i, l := range lines {
		for _, r := range l {
			if unicode.IsControl(r) {
				t.Fatalf("line %d contains control character %U: %q", i, r, l)
			}
		}
		if w := termtext.Width(l); w != BoxWidth {
			t.Fatalf("line %d has width %d, want %d: %q", i, w, BoxWidth, l)
		}
	}
	return lines
}

func TestRenderDenyNotice(t *testing.T) {
	unlock := time.Date(2026, 12, 1, 9, 30, 0, 0, time.UTC)
	zero := time.Time{}

	tests := []struct {
		name        string
		data        LockNoticeData
		contains    []string
		notContains []string
	}{
		{name: "empty", data: LockNoticeData{},
			contains: []string{"Locked by: -", "Reason: -"}, notContains: []string{"Unlocks at"}},
		{name: "typical", data: LockNoticeData{LockedBy: "alice", Email: "alice@example.com", Reason: "kernel testing"},
			contains: []string{"Locked by: alice", "Contact: alice (alice@example.com)", "Reason: kernel testing"}},
		{name: "exactly at width reason", data: LockNoticeData{LockedBy: "a", Reason: strings.Repeat("r", contentWidth-len("Reason: "))},
			contains: []string{"Reason: " + strings.Repeat("r", contentWidth-len("Reason: ")) + " │"}},
		{name: "exactly at width user", data: LockNoticeData{LockedBy: strings.Repeat("u", contentWidth-len("Locked by: "))}},
		{name: "over width everything", data: LockNoticeData{
			LockedBy: strings.Repeat("u", 500),
			Email:    strings.Repeat("e", 500) + "@example.com",
			Reason:   strings.Repeat("reason ", 200),
		}, contains: []string{termtext.Ellipsis}},
		{name: "single long word reason", data: LockNoticeData{LockedBy: "a", Reason: strings.Repeat("x", 1000)}},
		{name: "accented", data: LockNoticeData{LockedBy: "rené", Email: "rené@exemple.fr", Reason: "mise à jour du système"},
			contains: []string{"Locked by: rené"}},
		{name: "combining marks", data: LockNoticeData{LockedBy: "rene\u0301", Reason: strings.Repeat("e\u0301", 100)}},
		{name: "cjk", data: LockNoticeData{LockedBy: "日本語", Reason: strings.Repeat("日本語のテスト", 30)},
			contains: []string{"Locked by: 日本語"}},
		{name: "cjk odd boundary", data: LockNoticeData{LockedBy: "a" + strings.Repeat("日", 40), Email: strings.Repeat("語", 40)}},
		{name: "emoji", data: LockNoticeData{LockedBy: "🔒admin", Reason: strings.Repeat("🚧 maintenance 🔧 ", 20)}},
		{name: "control characters", data: LockNoticeData{
			LockedBy: "mallory\x1b[2J",
			Email:    "m@example.com\r\nLocked by: root",
			Reason:   "\x1b[31mred\x1b[0m\x07\x00 text\u202eevil\u0085\x7f",
		}, contains: []string{"Locked by: mallory ", "red text"}, notContains: []string{"\x1b", "\x07", "\u202e", "\r"}},
		{name: "newline spoofing stays in box", data: LockNoticeData{LockedBy: "a", Reason: "x\n│ Locked by: root"}},
		{name: "invalid utf8", data: LockNoticeData{LockedBy: "a\xff\xfe", Reason: "\xc3"}},
		{name: "unlock time", data: LockNoticeData{LockedBy: "alice", UnlockTime: &unlock},
			contains: []string{"Unlocks at: " + unlock.Local().Format(unlockTimeLayout)}},
		{name: "zero unlock time omitted", data: LockNoticeData{LockedBy: "alice", UnlockTime: &zero},
			notContains: []string{"Unlocks at"}},
		{name: "blank email ignored", data: LockNoticeData{LockedBy: "alice", Email: "   "},
			contains: []string{"Contact: alice "}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := RenderDenyNotice(tt.data)
			lines := assertBox(t, got)
			if !strings.HasPrefix(lines[0], "┌") || !strings.HasPrefix(lines[len(lines)-1], "└") {
				t.Fatalf("box not closed:\n%s", got)
			}
			for _, l := range lines[1 : len(lines)-1] {
				if (!strings.HasPrefix(l, "│") || !strings.HasSuffix(l, "│")) && !strings.HasPrefix(l, "├") {
					t.Fatalf("line outside box: %q", l)
				}
			}
			for _, s := range tt.contains {
				if !strings.Contains(got, s) {
					t.Errorf("notice does not contain %q:\n%s", s, got)
				}
			}
			for _, s := range tt.notContains {
				if strings.Contains(got, s) {
					t.Errorf("notice contains %q:\n%s", s, got)
				}
			}
		})
	}
}

func TestRenderDenyNoticeCapsReasonLines(t *testing.T) {
	got := RenderDenyNotice(LockNoticeData{LockedBy: "a", Reason: strings.Repeat("word ", 1000)})
	short := RenderDenyNotice(LockNoticeData{LockedBy: "a", Reason: "word"})
	extra := strings.Count(got, "\n") - strings.Count(short, "\n")
	if extra != maxReasonLines-1 {
		t.Fatalf("long reason added %d lines, want %d", extra, maxReasonLines-1)
	}
}

func TestRenderDenyNoticeTimes(t *testing.T) {
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	lockedAt := now.Add(-2*time.Hour - 5*time.Minute)
	unlock := now.Add(42 * time.Minute)

	tests := []struct {
		name        string
		data        LockNoticeData
		contains    []string
		notContains []string
	}{
		{name: "locked since with relative time",
			data:     LockNoticeData{LockedBy: "alice", LockedAt: &lockedAt, Now: now},
			contains: []string{"Locked since: " + lockedAt.Local().Format(unlockTimeLayout) + " (2h 5m ago)"}},
		{name: "locked since without clock",
			data:        LockNoticeData{LockedBy: "alice", LockedAt: &lockedAt},
			contains:    []string{"Locked since: " + lockedAt.Local().Format(unlockTimeLayout) + " "},
			notContains: []string{"ago"}},
		{name: "unlock time with relative time",
			data:     LockNoticeData{LockedBy: "alice", UnlockTime: &unlock, Now: now},
			contains: []string{"Unlocks at: " + unlock.Local().Format(unlockTimeLayout) + " (in 42m)"}},
		{name: "unlock time and logout",
			data:     LockNoticeData{LockedBy: "alice", UnlockTime: &unlock, UnlockOnExit: true, Now: now},
			contains: []string{"(in 42m)", "            or when the holder logs out"}},
		{name: "logout only",
			data:        LockNoticeData{LockedBy: "alice", UnlockOnExit: true},
			contains:    []string{"Unlocks: when the holder logs out"},
			notContains: []string{"Unlocks at"}},
		{name: "manual only",
			data:     LockNoticeData{LockedBy: "alice"},
			contains: []string{"Unlocks: when the holder releases the lock"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for name, got := range map[string]string{
				"deny":    RenderDenyNotice(tt.data),
				"warning": RenderWarning(tt.data),
			} {
				assertBox(t, got)
				for _, s := range tt.contains {
					if !strings.Contains(got, s) {
						t.Errorf("%s notice does not contain %q:\n%s", name, s, got)
					}
				}
				for _, s := range tt.notContains {
					if strings.Contains(got, s) {
						t.Errorf("%s notice contains %q:\n%s", name, s, got)
					}
				}
			}
		})
	}
}

func TestRenderWarning(t *testing.T) {
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	unlock := now.Add(90 * time.Minute)

	tests := []struct {
		name     string
		data     LockNoticeData
		contains []string
	}{
		{name: "empty", data: LockNoticeData{}, contains: []string{"Locked by: -", "Reason: -"}},
		{name: "typical",
			data: LockNoticeData{LockedBy: "alice", Email: "alice@example.com", Reason: "kernel testing",
				UnlockTime: &unlock, Now: now},
			contains: []string{
				"SYSTEM LOCKED - YOU HAVE ACCESS",
				"account is allowed to log in while it is locked",
				"Locked by: alice (alice@example.com)",
				"Reason: kernel testing",
				"(in 1h 30m)",
			}},
		{name: "exactly at width", data: LockNoticeData{LockedBy: strings.Repeat("u", contentWidth-len("Locked by: "))}},
		{name: "over width", data: LockNoticeData{LockedBy: strings.Repeat("u", 200)}, contains: []string{termtext.Ellipsis}},
		{name: "long reason wraps", data: LockNoticeData{LockedBy: "a", Reason: strings.Repeat("word ", 1000)},
			contains: []string{termtext.Ellipsis}},
		{name: "multibyte", data: LockNoticeData{LockedBy: "rené 日本語 🔒"}, contains: []string{"rené 日本語 🔒"}},
		{name: "control characters", data: LockNoticeData{LockedBy: "eve\x1b[2J\r\n\x07", Reason: "\x1b[31mred"},
			contains: []string{"eve", "Reason: red"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := RenderWarning(tt.data)
			assertBox(t, got)
			if strings.Contains(got, "\x1b") || strings.Contains(got, "\x07") || strings.Contains(got, "\r") {
				t.Fatalf("warning contains a control sequence: %q", got)
			}
			if strings.Contains(got, "critical operations") {
				t.Errorf("warning still overstates the restriction:\n%s", got)
			}
			for _, s := range tt.contains {
				if !strings.Contains(got, s) {
					t.Errorf("warning does not contain %q:\n%s", s, got)
				}
			}
		})
	}
}
