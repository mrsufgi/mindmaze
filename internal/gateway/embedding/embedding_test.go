package embedding

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
)

// modelFolder holds what the Dockerfile's `model` stage makes.
func modelFolder(t *testing.T) string {
	t.Helper()
	folder := os.Getenv("MODEL_DIR")
	if folder == "" {
		if testing.Short() {
			t.Skip("needs MODEL_DIR")
		}
		t.Fatal("set MODEL_DIR to the folder of the model, or run with -short")
	}
	return folder
}

// The numbers come from Hugging Face's own tokenizers library, 0.23.3.
func TestTokensMatchTheOriginalTokenizer(t *testing.T) {
	words, err := openWordPiece(filepath.Join(modelFolder(t), "tokenizer.json"))
	if err != nil {
		t.Fatal(err)
	}
	for text, want := range map[string][]int64{
		"Why does the build fail?":                               {2339, 2515, 1996, 3857, 8246, 1029},
		"glaze_batch() in kiln-timers.ts, see #1234":             {1043, 24472, 1035, 14108, 1006, 1007, 1999, 11382, 19666, 1011, 25309, 2015, 1012, 24529, 1010, 2156, 1001, 13138, 2549},
		"Café naïve Ünïcode ÀÉ":                                  {7668, 15743, 27260, 29347},
		"東京タワー and 한국어 text":                                     {1879, 1755, 1709, 30262, 30265, 1998, 1469, 30006, 30021, 29991, 30014, 30020, 29999, 30008, 3793},
		"שלום עולם":                                              {1266, 29799, 29792, 29800, 1259, 29792, 29799, 29800},
		"tabs\tand\nlines\r\n\x00\x07 bell\u200b zero\u00a0nbsp": {21628, 2015, 1998, 3210, 4330, 5717, 1050, 5910, 2361},
		"emoji 😀 → arrow … “quotes” — dash":                      {7861, 29147, 2072, 100, 1585, 8612, 1529, 1523, 16614, 1524, 1517, 11454},
		strings.Repeat("x", 101) + " y":                          {100, 1061},
		"İstanbul ISTANBUL":                                      {9960, 9960},
		"":                                                       {},
		" \u00a0 ":                                               {},
		"½ ² Ⅷ ﬁ":                                                {1092, 1082, 100, 1984},
		"a+b=c $5 <tag> `code` ^~|":                              {1037, 1009, 1038, 1027, 1039, 1002, 1019, 1026, 6415, 1028, 1036, 3642, 1036, 1034, 1066, 1064},
		"\ufffd bad":                                             {2919},
		"𠀀 rare han":                                             {100, 4678, 7658},
		"ΑΣ ΣΑΣ":                                                 {1155, 29733, 1173, 14608, 29733},
	} {
		got := words.tokens(text)
		if diff := cmp.Diff(slices.Concat([]int64{101}, want, []int64{102}), got); diff != "" {
			t.Errorf("%q (-want +got):\n%s", text, diff)
		}
	}
	long := words.tokens(strings.Repeat("teapots ", 2000))
	if len(long) != maxTokens || long[maxTokens-1] != 102 {
		t.Errorf("a long text gives %d tokens, the last is %d", len(long), long[len(long)-1])
	}
}

// The numbers come from Hugging Face's tokenizers and ONNX Runtime in Python, with the same files.
func TestVectorsMatchTheOriginalModel(t *testing.T) {
	model, err := Open(modelFolder(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		embed func(string) ([]float32, error)
		text  string
		want  []float32
	}{
		{model.Question, "How do we stop the glaze from cracking?", []float32{-0.001, 0.052, 0.102, -0.001, 0.049, -0.017}},
		{
			model.Note, "No more fine lines on the bowls. They now cool down slowly in the closed kiln, so the surface stays whole.",
			[]float32{-0.015, 0.052, 0.079, 0.007, -0.005, 0.027},
		},
	} {
		got, embedErr := tt.embed(tt.text)
		if embedErr != nil {
			t.Fatal(embedErr)
		}
		if len(got) != size {
			t.Fatalf("%q has %d numbers", tt.text, len(got))
		}
		// Processors round the 8-bit model a little differently.
		if diff := cmp.Diff(tt.want, got[:6], cmpopts.EquateApprox(0, 0.01)); diff != "" {
			t.Errorf("%q (-want +got):\n%s", tt.text, diff)
		}
	}
}
