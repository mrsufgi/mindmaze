package embedding

import (
	"encoding/json/v2"
	"fmt"
	"os"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

const (
	// maxTokens is the longest text the model reads, its first and last mark included.
	maxTokens = 512
	// maxWordRunes is where BERT stops looking for the pieces of a word.
	maxWordRunes = 100
)

// wordPiece turns text into the token numbers of an uncased BERT model.
type wordPiece struct {
	vocabulary           map[string]int64
	first, last, unknown int64
}

func openWordPiece(path string) (*wordPiece, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var file struct {
		Model struct {
			Vocab map[string]int64 `json:"vocab"`
		} `json:"model"`
	}
	if err = json.Unmarshal(raw, &file); err != nil {
		return nil, fmt.Errorf("reading %s: %w", path, err)
	}
	w := &wordPiece{vocabulary: file.Model.Vocab}
	for mark, number := range map[string]*int64{"[CLS]": &w.first, "[SEP]": &w.last, "[UNK]": &w.unknown} {
		var ok bool
		if *number, ok = w.vocabulary[mark]; !ok {
			return nil, fmt.Errorf("the vocabulary has no %s", mark)
		}
	}
	return w, nil
}

// tokens cuts text that is too long for the model.
func (w *wordPiece) tokens(text string) []int64 {
	tokens := []int64{w.first}
	for word := range strings.FieldsSeq(spaced(text)) {
		tokens = append(tokens, w.pieces([]rune(word))...)
		if len(tokens) >= maxTokens {
			tokens = tokens[:maxTokens-1]
			break
		}
	}
	return append(tokens, w.last)
}

// spaced lowers text, drops accents and control characters, and puts spaces around each mark and Chinese character.
func spaced(text string) string {
	var out strings.Builder
	out.Grow(len(text) + len(text)/4)
	for _, r := range norm.NFD.String(text) {
		switch {
		case r == '\t' || r == '\n' || r == '\r' || unicode.IsSpace(r) && !unicode.IsControl(r):
			out.WriteByte(' ')
		case r == unicode.ReplacementChar || unicode.In(r, unicode.Mn, unicode.C):
		case unicode.IsPunct(r) || r < unicode.MaxASCII && unicode.IsSymbol(r) || isHan(r):
			out.WriteByte(' ')
			out.WriteRune(r)
			out.WriteByte(' ')
		default:
			out.WriteRune(unicode.ToLower(r))
		}
	}
	return out.String()
}

// isHan holds for the blocks BERT was trained to split, which are fewer than unicode.Han.
func isHan(r rune) bool {
	return r >= 0x4E00 && r <= 0x9FFF || r >= 0x3400 && r <= 0x4DBF || r >= 0x20000 && r <= 0x2A6DF ||
		r >= 0x2A700 && r <= 0x2CEAF || r >= 0xF900 && r <= 0xFAFF || r >= 0x2F800 && r <= 0x2FA1F
}

// pieces takes the longest known piece from the front of a word until nothing is left.
func (w *wordPiece) pieces(word []rune) []int64 {
	if len(word) > maxWordRunes {
		return []int64{w.unknown}
	}
	var pieces []int64
	prefix := ""
	for len(word) > 0 {
		end := len(word)
		number, ok := w.vocabulary[prefix+string(word)]
		for !ok {
			end--
			if end == 0 {
				return []int64{w.unknown}
			}
			number, ok = w.vocabulary[prefix+string(word[:end])]
		}
		pieces = append(pieces, number)
		word, prefix = word[end:], "##"
	}
	return pieces
}
