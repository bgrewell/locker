package access

import (
	"strings"
	"time"

	"locker/internal/termtext"
	"locker/internal/timefmt"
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
	// unlockTimeLayout formats the lock and auto-unlock times in notices.
	unlockTimeLayout = "2006-01-02 15:04:05 MST"
)

// LockNoticeData holds the dynamic data for the lock notices. Every text
// field is sanitised when a notice is rendered, so callers may pass untrusted
// data.
type LockNoticeData struct {
	// LockedBy is the name of the lock holder.
	LockedBy string
	// AllowedUsers may log in while the system is locked. The notices do not currently show them.
	AllowedUsers []string
	// AllowedGroups lists groups whose members may log in while the system is locked. The notices do not
	// currently show them.
	AllowedGroups []string
	// UnlockTime is optional; if nil or zero, the auto-unlock time is omitted.
	UnlockTime *time.Time
	// UnlockOnExit reports whether the lock is released when the holder logs
	// out.
	UnlockOnExit bool
	// LockedAt is optional; if nil or zero, the "Locked since" line is
	// omitted.
	LockedAt *time.Time
	// Now is the reference time for relative times such as "in 42m". When it
	// is zero, only absolute times are shown.
	Now time.Time
	// Email is optional; if provided, it is shown as the contact alongside
	// LockedBy.
	Email string
	// Reason is optional; if provided, it is included in the notice.
	Reason string
}

// sanitized returns the holder, contact and reason of data, sanitised and
// capped for display.
func (data LockNoticeData) sanitized() (holder, contact, reason string) {
	holder = orDash(termtext.Sanitize(data.LockedBy, termtext.MaxUserRunes))
	email := termtext.Sanitize(data.Email, termtext.MaxEmailRunes)
	reason = termtext.Sanitize(data.Reason, termtext.MaxReasonRunes)
	contact = holder
	if strings.TrimSpace(email) != "" {
		contact += " (" + email + ")"
	}
	return holder, contact, reason
}

// timeLines returns the "Locked since" and unlock lines for data.
func (data LockNoticeData) timeLines() []string {
	var lines []string
	if data.LockedAt != nil && !data.LockedAt.IsZero() {
		lines = append(lines, "Locked since: "+data.formatTime(*data.LockedAt))
	}
	hasTime := data.UnlockTime != nil && !data.UnlockTime.IsZero()
	switch {
	case hasTime && data.UnlockOnExit:
		const label = "Unlocks at: "
		lines = append(lines,
			label+data.formatTime(*data.UnlockTime),
			strings.Repeat(" ", termtext.Width(label))+"or when the holder logs out")
	case hasTime:
		lines = append(lines, "Unlocks at: "+data.formatTime(*data.UnlockTime))
	case data.UnlockOnExit:
		lines = append(lines, "Unlocks: when the holder logs out")
	default:
		lines = append(lines, "Unlocks: when the holder releases the lock")
	}
	return lines
}

// formatTime returns t in local time, followed by its distance from Now when
// Now is set.
func (data LockNoticeData) formatTime(t time.Time) string {
	s := t.Local().Format(unlockTimeLayout)
	if !data.Now.IsZero() {
		s += " (" + timefmt.Relative(t, data.Now) + ")"
	}
	return s
}

// RenderDenyNotice returns the boxed notice shown to a user who is denied
// access because the system is locked. Untrusted fields are stripped of
// control characters, capped in length and fitted to the box, so the result
// never breaks the box layout regardless of input.
func RenderDenyNotice(data LockNoticeData) string {
	holder, contact, reason := data.sanitized()

	lines := []string{"", borderTop(), boxLine(center("SYSTEM LOCK NOTICE")), borderMid()}
	for _, l := range []string{
		"This system is currently restricted to ensure exclusive access for",
		"scheduled testing and/or maintenance. If you require access during",
		"this lockout period please contact the lock holder for further",
		"assistance.",
		"",
		"Locked by: " + holder,
		"Contact: " + contact,
	} {
		lines = append(lines, boxLine(l))
	}
	lines = append(lines, boxLines(labelledLines("Reason: ", orDash(reason), maxReasonLines))...)
	lines = append(lines, boxLines(data.timeLines())...)
	lines = append(lines, boxLine(""), borderBottom())
	return strings.Join(lines, "\n")
}

// RenderWarning returns the boxed notice shown to a user who is permitted to
// log in while the system is locked. It names the lock holder, the reason and
// when the lock ends. The output is plain text, because the PAM conversation
// is not necessarily a terminal that understands colour escapes.
func RenderWarning(data LockNoticeData) string {
	_, contact, reason := data.sanitized()

	lines := []string{borderTop(), boxLine(center("SYSTEM LOCKED - YOU HAVE ACCESS")), borderMid()}
	for _, l := range termtext.Wrap("This system is locked for exclusive use by the user below. Your "+
		"account is allowed to log in while it is locked; other users are turned away. Please "+
		"coordinate with the lock holder before making changes.", contentWidth, 0) {
		lines = append(lines, boxLine(l))
	}
	lines = append(lines, boxLine(""), boxLine("Locked by: "+contact))
	lines = append(lines, boxLines(labelledLines("Reason: ", orDash(reason), maxReasonLines))...)
	lines = append(lines, boxLines(data.timeLines())...)
	lines = append(lines, borderBottom())
	return strings.Join(lines, "\n")
}

// boxLines returns each of contents fitted to the box with boxLine.
func boxLines(contents []string) []string {
	out := make([]string, len(contents))
	for i, c := range contents {
		out[i] = boxLine(c)
	}
	return out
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
