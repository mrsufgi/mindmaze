package memory

import (
	"strings"
	"unicode"
	"unicode/utf16"
)

// width is how many UTF-16 units a character takes at the client, which counts after it wrote < as &lt; and > as &gt;.
func width(r rune) int {
	if r == '<' || r == '>' {
		return len("&lt;")
	}
	return utf16.RuneLen(r)
}

// units is the length of s as clients count it.
func units(s string) int {
	count := 0
	for _, r := range s {
		count += width(r)
	}
	return count
}

// clip cuts s to at most limit units and never inside a character.
func clip(s string, limit int) string {
	count := 0
	for i, r := range s {
		if count += width(r); count > limit {
			return s[:i]
		}
	}
	return s
}

// flat puts s on one line.
func flat(s string) string { return strings.Join(strings.Fields(s), " ") }

// oneLine puts s on one line and clips it.
func oneLine(s string, limit int) string { return clip(flat(s), limit) }

// wordsIn splits s into lower-case words of letters and digits.
func wordsIn(s string) []string {
	return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsNumber(r) })
}
