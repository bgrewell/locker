package termtext

import (
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"
)

func TestSanitize(t *testing.T) {
	tests := []struct {
		name     string
		in       string
		maxRunes int
		want     string
	}{
		{name: "empty", in: "", want: ""},
		{name: "plain ascii kept", in: "maintenance window", want: "maintenance window"},
		{name: "spaces kept", in: "  a  b  ", want: "  a  b  "},
		{name: "newline becomes space", in: "line1\nline2", want: "line1 line2"},
		{name: "crlf becomes spaces", in: "a\r\nb", want: "a  b"},
		{name: "tab becomes space", in: "a\tb", want: "a b"},
		{name: "line separator becomes space", in: "a\u2028b\u2029c", want: "a b c"},
		{name: "csi sequence removed", in: "\x1b[1;31mred\x1b[0m", want: "red"},
		{name: "clear screen removed", in: "x\x1b[2Jy", want: "xy"},
		{name: "lone esc removed", in: "a\x1bb", want: "ab"},
		{name: "osc esc removed", in: "a\x1b]0;title\x07b", want: "a]0;titleb"},
		{name: "unterminated csi removed", in: "a\x1b[31", want: "a"},
		{name: "malformed csi drops esc only", in: "a\x1b[\x01b", want: "a[b"},
		{name: "bell and backspace removed", in: "a\x07\x08b", want: "ab"},
		{name: "nul removed", in: "a\x00b", want: "ab"},
		{name: "del removed", in: "a\x7fb", want: "ab"},
		{name: "c1 csi removed", in: "a\u009b31mb", want: "a31mb"},
		{name: "c1 nel removed", in: "a\u0085b", want: "ab"},
		{name: "bidi override removed", in: "abc\u202edcba\u202c", want: "abcdcba"},
		{name: "bidi isolate removed", in: "\u2066x\u2069\u200f", want: "x"},
		{name: "zero width characters removed", in: "a\u200bb\u200dc\u2060d\ufeffe", want: "abcde"},
		{name: "tag characters removed", in: "x\U000e0041\U000e007fy", want: "xy"},
		{name: "invalid utf8 removed", in: "a\xffb\xc3", want: "ab"},
		{name: "multibyte kept", in: "café 日本語 🔒", want: "café 日本語 🔒"},
		{name: "truncated to max runes", in: "日本語テキスト", maxRunes: 3, want: "日本語"},
		{name: "truncation counts kept runes only", in: "\x1b[31mabcdef", maxRunes: 4, want: "abcd"},
		{name: "exactly max runes", in: "abc", maxRunes: 3, want: "abc"},
		{name: "zero max means unlimited", in: strings.Repeat("a", 500), maxRunes: 0, want: strings.Repeat("a", 500)},
		{name: "negative max means unlimited", in: "abc", maxRunes: -1, want: "abc"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Sanitize(tt.in, tt.maxRunes)
			if got != tt.want {
				t.Fatalf("Sanitize(%q, %d) = %q, want %q", tt.in, tt.maxRunes, got, tt.want)
			}
			if !utf8.ValidString(got) {
				t.Fatalf("Sanitize(%q) returned invalid UTF-8 %q", tt.in, got)
			}
			for _, r := range got {
				if unicode.IsControl(r) || isBidiControl(r) {
					t.Fatalf("Sanitize(%q) kept control character %U", tt.in, r)
				}
			}
		})
	}
}

func TestRuneWidth(t *testing.T) {
	tests := []struct {
		name string
		r    rune
		want int
	}{
		{name: "ascii", r: 'a', want: 1},
		{name: "latin accented", r: 'é', want: 1},
		{name: "combining acute", r: '\u0301', want: 0},
		{name: "zero width space", r: '\u200b', want: 0},
		{name: "zero width joiner", r: '\u200d', want: 0},
		{name: "variation selector", r: '\ufe0f', want: 0},
		{name: "control", r: '\x1b', want: 0},
		{name: "nul", r: 0, want: 0},
		{name: "cjk", r: '日', want: 2},
		{name: "hiragana", r: 'あ', want: 2},
		{name: "hangul", r: '한', want: 2},
		{name: "fullwidth a", r: 'Ａ', want: 2},
		{name: "emoji lock", r: '🔒', want: 2},
		{name: "emoji face", r: '😀', want: 2},
		{name: "box drawing", r: '│', want: 1},
		{name: "ellipsis", r: '…', want: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := RuneWidth(tt.r); got != tt.want {
				t.Fatalf("RuneWidth(%U) = %d, want %d", tt.r, got, tt.want)
			}
		})
	}
}

func TestWidth(t *testing.T) {
	tests := []struct {
		in   string
		want int
	}{
		{"", 0},
		{"abc", 3},
		{"café", 4},
		{"cafe\u0301", 4},
		{"日本語", 6},
		{"a🔒b", 4},
	}
	for _, tt := range tests {
		if got := Width(tt.in); got != tt.want {
			t.Errorf("Width(%q) = %d, want %d", tt.in, got, tt.want)
		}
	}
}

func TestFit(t *testing.T) {
	tests := []struct {
		name  string
		in    string
		width int
		want  string
	}{
		{name: "pads short", in: "ab", width: 5, want: "ab   "},
		{name: "exact width unchanged", in: "abcde", width: 5, want: "abcde"},
		{name: "truncates long", in: "abcdefgh", width: 5, want: "abcd…"},
		{name: "empty padded", in: "", width: 3, want: "   "},
		{name: "zero width", in: "abc", width: 0, want: ""},
		{name: "negative width", in: "abc", width: -4, want: ""},
		{name: "width one truncation", in: "abc", width: 1, want: "…"},
		{name: "wide exact", in: "日本", width: 4, want: "日本"},
		{name: "wide truncated", in: "日本語", width: 5, want: "日本…"},
		{name: "wide straddling padded", in: "日本語", width: 4, want: "日… "},
		{name: "emoji truncated", in: "🔒🔒🔒", width: 4, want: "🔒… "},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Fit(tt.in, tt.width)
			if got != tt.want {
				t.Fatalf("Fit(%q, %d) = %q, want %q", tt.in, tt.width, got, tt.want)
			}
			if w := Width(got); w != max(tt.width, 0) {
				t.Fatalf("Fit(%q, %d) has width %d", tt.in, tt.width, w)
			}
		})
	}
}

func TestWrap(t *testing.T) {
	tests := []struct {
		name     string
		in       string
		width    int
		maxLines int
		want     []string
	}{
		{name: "empty", in: "", width: 10, want: nil},
		{name: "blank", in: "   ", width: 10, want: nil},
		{name: "zero width", in: "abc", width: 0, want: nil},
		{name: "fits one line", in: "hello world", width: 11, want: []string{"hello world"}},
		{name: "breaks at space", in: "hello world", width: 8, want: []string{"hello", "world"}},
		{name: "collapses runs of spaces", in: "a   b", width: 10, want: []string{"a b"}},
		{name: "breaks long word", in: "abcdefghij", width: 4, want: []string{"abcd", "efgh", "ij"}},
		{name: "long word after short", in: "a bcdefgh", width: 4, want: []string{"a", "bcde", "fgh"}},
		{name: "wide chars", in: "日本語日本語", width: 5, want: []string{"日本", "語日", "本語"}},
		{name: "max lines with ellipsis", in: "one two three four", width: 5, maxLines: 2, want: []string{"one", "two…"}},
		{name: "max lines truncates full line", in: "aaaaa bbbbb ccccc", width: 5, maxLines: 2, want: []string{"aaaaa", "bbbb…"}},
		{name: "max lines not exceeded", in: "one two", width: 5, maxLines: 2, want: []string{"one", "two"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Wrap(tt.in, tt.width, tt.maxLines)
			if strings.Join(got, "|") != strings.Join(tt.want, "|") || len(got) != len(tt.want) {
				t.Fatalf("Wrap(%q, %d, %d) = %q, want %q", tt.in, tt.width, tt.maxLines, got, tt.want)
			}
			for _, l := range got {
				if Width(l) > tt.width {
					t.Fatalf("line %q exceeds width %d", l, tt.width)
				}
			}
		})
	}
}
