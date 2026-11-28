package access

import (
	"strings"
	"time"

	"locker/internal/termtext"
)

// Notice box geometry. Every line of a notice is BoxWidth columns wide: a
// border character, a space, contentWidth columns of text, a space and a
// border character.
const (
	// BoxWidth is the display width, in terminal columns, of every line of a
	// rendered notice.
	BoxWidth     = 70
	contentWidth = BoxWidth - 4
	// maxReasonLines caps how many lines a wrapped lock reason may take.
	maxReasonLines = 4
	// unlockTimeLayout formats the auto-unlock time in notices.
	unlockTimeLayout = "2006-01-02 15:04:05 MST"
)

// ANSI styles used by the admin warning.
const (
	ansiReset  = "\033[0m"
	ansiBorder = "\033[1;31m"
	ansiTitle  = "\033[1;33m"
	ansiText   = "\033[1;37m"
	ansiValue  = "\033[1;32m"
)

// LockNoticeData holds the dynamic data for the lock notice. Every field is
// sanitised when the notice is rendered, so callers may pass untrusted data.
type LockNoticeData struct {
	LockedBy      string
	AllowedUsers  []string
	AllowedGroups []string
	// UnlockTime is optional; if nil or zero, the auto-unlock line is omitted.
	UnlockTime *time.Time
	// Email is optional; if provided, it is shown as the contact alongside
	// LockedBy.
	Email string
	// Reason is optional; if provided, it is included in the notice.
	Reason string
}

// RenderDenyNotice returns the boxed notice shown to a user who is denied
// access because the system is locked. Untrusted fields are stripped of
// control characters, capped in length and fitted to the box, so the result
// never breaks the box layout regardless of input.
func RenderDenyNotice(data LockNoticeData) string {
	lockedBy := orDash(termtext.Sanitize(data.LockedBy, termtext.MaxUserRunes))
	email := termtext.Sanitize(data.Email, termtext.MaxEmailRunes)
	reason := termtext.Sanitize(data.Reason, termtext.MaxReasonRunes)

	contact := lockedBy
	if strings.TrimSpace(email) != "" {
		contact += " (" + email + ")"
	}

	var b strings.Builder
	b.WriteString("\n")
	b.WriteString(borderTop() + "\n")
	b.WriteString(boxLine(center("SYSTEM LOCK NOTICE")) + "\n")
	b.WriteString(borderMid() + "\n")
	for _, l := range []string{
		"This system is currently restricted to ensure exclusive access for",
		"scheduled testing and/or maintenance. If you require access during",
		"this lockout period please contact the lock holder for further",
		"assistance.",
		"",
	} {
		b.WriteString(boxLine(l) + "\n")
	}
	b.WriteString(boxLine("Locked by: "+lockedBy) + "\n")
	b.WriteString(boxLine("Contact: "+contact) + "\n")
	for _, l := range labelledLines("Reason: ", orDash(reason), maxReasonLines) {
		b.WriteString(boxLine(l) + "\n")
	}
	if data.UnlockTime != nil && !data.UnlockTime.IsZero() {
		b.WriteString(boxLine("Unlocks at: "+data.UnlockTime.Local().Format(unlockTimeLayout)) + "\n")
	}
	b.WriteString(boxLine("") + "\n")
	b.WriteString(borderBottom())
	return b.String()
}

// RenderWarning returns the coloured admin warning shown to a user who is
// permitted to log in while the system is locked by lockedBy. The lockedBy
// value is sanitised and fitted to the box.
func RenderWarning(lockedBy string) string {
	holder := orDash(termtext.Sanitize(lockedBy, termtext.MaxUserRunes))
	bar := ansiBorder + "│" + ansiReset

	text := func(s string) string {
		return bar + ansiText + " " + termtext.Fit(s, contentWidth) + " " + ansiReset + bar
	}

	const label = "Locked by: "
	lines := []string{
		ansiBorder + borderTop() + ansiReset,
		bar + ansiTitle + " " + center("ADMIN WARNING") + " " + ansiReset + bar,
		ansiBorder + borderMid() + ansiReset,
		text("WARNING: This system is currently locked."),
		text("Please be advised that the system is under a temporary lock."),
		text("All critical operations and changes are restricted until the"),
		text("system is unlocked."),
		text(""),
		bar + ansiText + " " + label + ansiValue +
			termtext.Fit(holder, contentWidth-termtext.Width(label)) + ansiReset + ansiText + " " + ansiReset + bar,
		text(""),
		text("Proceed with extreme caution and contact the locking authority if"),
		text("you believe immediate action is required."),
		ansiBorder + borderBottom() + ansiReset,
	}
	return strings.Join(lines, "\n")
}

// boxLine returns content fitted to the box between two vertical borders.
func boxLine(content string) string {
	return "│ " + termtext.Fit(content, contentWidth) + " │"
}

// labelledLines wraps value after label, indenting continuation lines to
// line up with the first line's value.
func labelledLines(label, value string, maxLines int) []string {
	lw := termtext.Width(label)
	wrapped := termtext.Wrap(value, contentWidth-lw, maxLines)
	if len(wrapped) == 0 {
		return []string{label}
	}
	out := make([]string, len(wrapped))
	indent := strings.Repeat(" ", lw)
	for i, l := range wrapped {
		if i == 0 {
			out[i] = label + l
		} else {
			out[i] = indent + l
		}
	}
	return out
}

// center returns s centred within the content width.
func center(s string) string {
	pad := max((contentWidth-termtext.Width(s))/2, 0)
	return termtext.Fit(strings.Repeat(" ", pad)+s, contentWidth)
}

// orDash returns s, or "-" when s is blank.
func orDash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "-"
	}
	return s
}

func borderTop() string    { return "┌" + strings.Repeat("─", BoxWidth-2) + "┐" }
func borderMid() string    { return "├" + strings.Repeat("─", BoxWidth-2) + "┤" }
func borderBottom() string { return "└" + strings.Repeat("─", BoxWidth-2) + "┘" }
