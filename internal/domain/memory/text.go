package memory

import (
	"strings"
	"unicode"
	"unicode/utf16"
)

// units is the length of s in UTF-16 units, which is how clients count.
func units(s string) int {
	count := 0
	for _, r := range s {
		count += utf16.RuneLen(r)
	}
	return count
}

// clip cuts s to at most limit UTF-16 units and never inside a character.
func clip(s string, limit int) string {
	count := 0
	for i, r := range s {
		if count += utf16.RuneLen(r); count > limit {
			return s[:i]
		}
	}
	return s
}

// oneLine puts s on one line and clips it.
func oneLine(s string, limit int) string { return clip(strings.Join(strings.Fields(s), " "), limit) }

// wordsIn splits s into lower-case words of letters and digits.
func wordsIn(s string) []string {
	return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsNumber(r) })
}
