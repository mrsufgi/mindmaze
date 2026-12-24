// Package embedding turns text into vectors that lie close together when the texts mean the same. It runs
// bge-small-en-v1.5 on the CPU, in this process.
package embedding

import (
	"fmt"
	"math"
	"os"
	"path/filepath"

	ort "github.com/yalue/onnxruntime_go"
)

const (
	// size is how many numbers a vector has.
	size = 384
	// The model was trained to find a passage for a question that starts like this.
	questionPrefix = "Represent this sentence for searching relevant passages: "
)

// Model is safe for use by many goroutines.
type Model struct {
	session *ort.DynamicAdvancedSession
	words   *wordPiece
}

// Open loads libonnxruntime.so, model.onnx and tokenizer.json from a folder.
func Open(folder string) (*Model, error) {
	words, err := openWordPiece(filepath.Join(folder, "tokenizer.json"))
	if err != nil {
		return nil, fmt.Errorf("opening the vocabulary: %w", err)
	}
	// Else the library reports how it is used to its maker.
	if err = os.Setenv("ORT_DISABLE_TELEMETRY", "1"); err != nil {
		return nil, fmt.Errorf("turning off ONNX Runtime's reports: %w", err)
	}
	ort.SetSharedLibraryPath(filepath.Join(folder, "libonnxruntime.so"))
	if err = ort.InitializeEnvironment(); err != nil {
		return nil, fmt.Errorf("starting ONNX Runtime: %w", err)
	}
	session, err := newSession(filepath.Join(folder, "model.onnx"))
	if err != nil {
		return nil, fmt.Errorf("opening the model: %w", err)
	}
	return &Model{session: session, words: words}, nil
}

func newSession(path string) (*ort.DynamicAdvancedSession, error) {
	options, err := ort.NewSessionOptions()
	if err != nil {
		return nil, err
	}
	defer func() { _ = options.Destroy() }()
	// One thread a text: a question takes about 10 ms, and filling old notes leaves the other processors alone.
	err = options.SetIntraOpNumThreads(1)
	if err != nil {
		return nil, err
	}
	return ort.NewDynamicAdvancedSession(path, []string{"input_ids", "attention_mask", "token_type_ids"},
		[]string{"last_hidden_state"}, options)
}

// Question returns the vector to look for notes with.
func (m *Model) Question(text string) ([]float32, error) { return m.Note(questionPrefix + text) }

// Note returns the vector a note is found by, with length 1.
func (m *Model) Note(text string) ([]float32, error) {
	tokens := m.words.tokens(text)
	used := make([]int64, len(tokens))
	for i := range used {
		used[i] = 1
	}
	inputs := make([]ort.Value, 0, 3)
	defer func() {
		for _, input := range inputs {
			_ = input.Destroy()
		}
	}()
	for _, numbers := range [][]int64{tokens, used, make([]int64, len(tokens))} {
		input, err := ort.NewTensor(ort.NewShape(1, int64(len(numbers))), numbers)
		if err != nil {
			return nil, fmt.Errorf("embedding: %w", err)
		}
		inputs = append(inputs, input)
	}
	outputs := []ort.Value{nil}
	if err := m.session.Run(inputs, outputs); err != nil {
		return nil, fmt.Errorf("embedding: %w", err)
	}
	defer func() { _ = outputs[0].Destroy() }()
	output, ok := outputs[0].(*ort.Tensor[float32])
	if !ok || len(output.GetData()) < size {
		return nil, fmt.Errorf("embedding: the model answered with %T", outputs[0])
	}
	// The first token's numbers stand for the whole text.
	return unit(output.GetData()[:size]), nil
}

// unit copies vector at length 1.
func unit(vector []float32) []float32 {
	var sum float64
	for _, v := range vector {
		sum += float64(v) * float64(v)
	}
	length := float32(math.Sqrt(sum))
	scaled := make([]float32, len(vector))
	for i, v := range vector {
		scaled[i] = v / length
	}
	return scaled
}
