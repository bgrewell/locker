// Package termtext makes untrusted text safe to show on a terminal and lays it
// out by display width.
//
// The PAM module renders lock notices from data that any local user can set
// through the lock API, so every field is passed through Sanitize before it is
// shown. The width helpers measure text in terminal columns so that boxes made
// of box-drawing characters stay aligned for non-ASCII input.
package termtext

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// Field length limits, in runes, applied to lock metadata. They are exported
// so that the server can apply the same limits when it accepts a lock.
const (
	// MaxReasonRunes caps the length of a lock reason.
	MaxReasonRunes = 256
	// MaxEmailRunes caps the length of a contact email address.
	MaxEmailRunes = 254
	// MaxUserRunes caps the length of a user or group name.
	MaxUserRunes = 64
)

// Ellipsis is appended by Fit and Wrap when they shorten text.
const Ellipsis = "…"

// Sanitize returns s with everything that could control or spoof a terminal
// removed, truncated to at most maxRunes runes. A maxRunes of zero or less
// disables truncation.
//
// It drops C0 and C1 control characters (including ESC and DEL), complete
// ANSI CSI escape sequences, bidirectional override and isolate characters,
// zero-width and tag characters, and invalid UTF-8. Tabs, newlines, carriage returns and Unicode line or
// paragraph separators become plain spaces so that words do not run together.
// Plain spaces are kept as they are.
func Sanitize(s string, maxRunes int) string {
	var b strings.Builder
	b.Grow(len(s))
	count := 0
	for i := 0; i < len(s); {
		if maxRunes > 0 && count >= maxRunes {
			break
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == utf8.RuneError && size == 1:
			// Drops invalid UTF-8.
		case r == 0x1b:
			i += escapeLen(s[i:])
			continue
		case r == '\t' || r == '\n' || r == '\r' || r == '\u2028' || r == '\u2029':
			b.WriteByte(' ')
			count++
		case unicode.IsControl(r) || isBidiControl(r) || isInvisibleFormat(r):
			// Drops the character.
		default:
			b.WriteRune(r)
			count++
		}
		i += size
	}
	return b.String()
}

// escapeLen returns the number of bytes taken by the escape sequence at the
// start of s, which must begin with ESC. For a CSI sequence (ESC '[' params
// final) it covers the whole sequence; otherwise it covers only the ESC byte.
func escapeLen(s string) int {
	if len(s) < 2 || s[1] != '[' {
		return 1
	}
	for j := 2; j < len(s); j++ {
		c := s[j]
		if c >= 0x40 && c <= 0x7e {
			return j + 1
		}
		if c < 0x20 || c > 0x3f {
			// Not a well-formed CSI sequence; drops only ESC.
			return 1
		}
	}
	// Unterminated sequence; drops the remainder.
	return len(s)
}

// isInvisibleFormat reports whether r is a zero-width or tag character that
// can hide or smuggle text without being visible.
func isInvisibleFormat(r rune) bool {
	switch {
	case r >= 0x200b && r <= 0x200f:
		return true
	case r >= 0x2060 && r <= 0x2064:
		return true
	case r == 0xfeff:
		return true
	case r >= 0xe0000 && r <= 0xe007f:
		return true
	}
	return false
}

// isBidiControl reports whether r is a bidirectional formatting character
// that can visually reorder text.
func isBidiControl(r rune) bool {
	switch {
	case r == 0x061c, r == 0x200e, r == 0x200f:
		return true
	case r >= 0x202a && r <= 0x202e:
		return true
	case r >= 0x2066 && r <= 0x2069:
		return true
	}
	return false
}

// RuneWidth returns the number of terminal columns r occupies: 0 for
// combining marks and other zero-width characters, 2 for East Asian wide and
// fullwidth characters and the common emoji blocks, and 1 otherwise.
//
// It is an approximation of wcwidth(3) that needs no external tables. Some
// ambiguous-width characters and emoji outside the listed blocks render
// differently between terminals; they are counted as one column.
func RuneWidth(r rune) int {
	switch {
	case r == 0:
		return 0
	case unicode.IsControl(r):
		return 0
	case unicode.In(r, unicode.Mn, unicode.Me, unicode.Cf):
		return 0
	case r == 0x200b:
		return 0
	case isWide(r):
		return 2
	}
	return 1
}

// wideRanges lists the East Asian wide/fullwidth and emoji ranges treated as
// two columns.
var wideRanges = [...][2]rune{
	{0x1100, 0x115f},   // Hangul Jamo initial consonants
	{0x231a, 0x231b},   // watch, hourglass
	{0x2329, 0x232a},   // angle brackets
	{0x23e9, 0x23ec},   // media control symbols
	{0x23f0, 0x23f0},   // alarm clock
	{0x23f3, 0x23f3},   // hourglass with flowing sand
	{0x25fd, 0x25fe},   // medium small squares
	{0x2614, 0x2615},   // umbrella, hot beverage
	{0x2648, 0x2653},   // zodiac
	{0x26a1, 0x26a1},   // high voltage
	{0x26aa, 0x26ab},   // circles
	{0x26bd, 0x26be},   // soccer, baseball
	{0x26c4, 0x26c5},   // snowman, sun behind cloud
	{0x26ce, 0x26ce},   // ophiuchus
	{0x26d4, 0x26d4},   // no entry
	{0x26ea, 0x26ea},   // church
	{0x26f2, 0x26f3},   // fountain, golf
	{0x26f5, 0x26f5},   // sailboat
	{0x26fa, 0x26fa},   // tent
	{0x26fd, 0x26fd},   // fuel pump
	{0x2705, 0x2705},   // check mark button
	{0x270a, 0x270b},   // raised fists
	{0x2728, 0x2728},   // sparkles
	{0x274c, 0x274c},   // cross mark
	{0x274e, 0x274e},   // cross mark button
	{0x2753, 0x2755},   // question marks
	{0x2757, 0x2757},   // exclamation mark
	{0x2795, 0x2797},   // plus, minus, divide
	{0x27b0, 0x27b0},   // curly loop
	{0x27bf, 0x27bf},   // double curly loop
	{0x2b1b, 0x2b1c},   // large squares
	{0x2b50, 0x2b50},   // star
	{0x2b55, 0x2b55},   // circle
	{0x2e80, 0x303e},   // CJK radicals, symbols and punctuation
	{0x3041, 0x33ff},   // kana, bopomofo, CJK compatibility
	{0x3400, 0x4dbf},   // CJK extension A
	{0x4e00, 0x9fff},   // CJK unified ideographs
	{0xa000, 0xa4cf},   // Yi
	{0xa960, 0xa97f},   // Hangul Jamo extended A
	{0xac00, 0xd7a3},   // Hangul syllables
	{0xf900, 0xfaff},   // CJK compatibility ideographs
	{0xfe10, 0xfe19},   // vertical forms
	{0xfe30, 0xfe6f},   // CJK compatibility forms, small forms
	{0xff00, 0xff60},   // fullwidth forms
	{0xffe0, 0xffe6},   // fullwidth signs
	{0x16fe0, 0x16fe4}, // ideographic symbols
	{0x17000, 0x18aff}, // Tangut
	{0x1b000, 0x1b2ff}, // kana supplement and extensions
	{0x1f004, 0x1f004}, // mahjong tile
	{0x1f0cf, 0x1f0cf}, // playing card
	{0x1f18e, 0x1f18e}, // AB button
	{0x1f191, 0x1f19a}, // squared words
	{0x1f200, 0x1f2ff}, // enclosed ideographic supplement
	{0x1f300, 0x1f64f}, // misc symbols and pictographs, emoticons
	{0x1f680, 0x1f6ff}, // transport and map symbols
	{0x1f7e0, 0x1f7eb}, // coloured circles and squares
	{0x1f90c, 0x1f9ff}, // supplemental symbols and pictographs
	{0x1fa70, 0x1faff}, // symbols and pictographs extended A
	{0x20000, 0x2fffd}, // CJK extension B onwards
	{0x30000, 0x3fffd}, // CJK extension G onwards
}

// isWide reports whether r falls in one of wideRanges.
func isWide(r rune) bool {
	if r < wideRanges[0][0] {
		return false
	}
	for _, rg := range wideRanges {
		if r < rg[0] {
			return false
		}
		if r <= rg[1] {
			return true
		}
	}
	return false
}

// Width returns the number of terminal columns s occupies, as the sum of
// RuneWidth over its runes.
func Width(s string) int {
	w := 0
	for _, r := range s {
		w += RuneWidth(r)
	}
	return w
}

// Fit returns s truncated or padded with spaces so that it occupies exactly
// width columns. Truncated text ends with Ellipsis. A wide character that
// would straddle the limit is dropped and replaced by padding. Fit returns an
// empty string when width is zero or negative.
func Fit(s string, width int) string {
	if width <= 0 {
		return ""
	}
	w := Width(s)
	if w <= width {
		return s + strings.Repeat(" ", width-w)
	}
	limit := width - Width(Ellipsis)
	var b strings.Builder
	used := 0
	for _, r := range s {
		rw := RuneWidth(r)
		if used+rw > limit {
			break
		}
		b.WriteRune(r)
		used += rw
	}
	b.WriteString(Ellipsis)
	used += Width(Ellipsis)
	return b.String() + strings.Repeat(" ", max(width-used, 0))
}

// Wrap splits s into lines of at most width columns, breaking at spaces where
// possible and inside words that are longer than a line. At most maxLines
// lines are returned; when text is cut off, the last line ends with Ellipsis.
// A maxLines of zero or less means no limit. Lines are not padded. Wrap
// returns nil for blank input or a non-positive width.
func Wrap(s string, width, maxLines int) []string {
	if width <= 0 {
		return nil
	}
	var lines []string
	var cur strings.Builder
	curW := 0
	flush := func() {
		lines = append(lines, cur.String())
		cur.Reset()
		curW = 0
	}
	for _, word := range strings.Fields(s) {
		ww := Width(word)
		if curW > 0 && curW+1+ww <= width {
			cur.WriteByte(' ')
			cur.WriteString(word)
			curW += 1 + ww
			continue
		}
		if curW > 0 {
			flush()
		}
		if ww <= width {
			cur.WriteString(word)
			curW = ww
			continue
		}
		// Breaks a word that does not fit on a line of its own.
		for _, r := range word {
			rw := RuneWidth(r)
			if curW+rw > width {
				flush()
			}
			cur.WriteRune(r)
			curW += rw
		}
	}
	if curW > 0 {
		flush()
	}
	if maxLines > 0 && len(lines) > maxLines {
		lines = lines[:maxLines]
		lines[maxLines-1] = truncateWithEllipsis(lines[maxLines-1], width)
	}
	return lines
}

// truncateWithEllipsis returns s shortened, if needed, so that s followed by
// Ellipsis fits in width columns, with Ellipsis appended.
func truncateWithEllipsis(s string, width int) string {
	limit := width - Width(Ellipsis)
	if limit < 0 {
		return ""
	}
	var b strings.Builder
	used := 0
	for _, r := range s {
		rw := RuneWidth(r)
		if used+rw > limit {
			break
		}
		b.WriteRune(r)
		used += rw
	}
	return strings.TrimRight(b.String(), " ") + Ellipsis
}
