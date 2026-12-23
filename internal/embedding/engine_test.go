package embedding

import (
	"context"
	"encoding/json"
	"math"
	"os"
	"reflect"
	"testing"
)

func TestWordPiece(t *testing.T) {
	e := &Engine{cfg: Config{MaxTokens: 6}, vocab: map[string]int64{"[PAD]": 0, "[UNK]": 1, "[CLS]": 2, "[SEP]": 3, "hello": 4, "world": 5, "##s": 6, "!": 7}}
	if got := e.tokenize("Héllo worlds!"); !reflect.DeepEqual(got, []int64{2, 4, 5, 6, 7, 3}) {
		t.Fatal(got)
	}
	if got := e.tokenize("missing"); !reflect.DeepEqual(got, []int64{2, 1, 3}) {
		t.Fatal(got)
	}
	if len(e.tokenize("hello hello hello hello hello hello")) != 6 {
		t.Fatal("truncation")
	}
}
func TestNormalize(t *testing.T) {
	v := []float32{3, 4}
	if err := Normalize(v); err != nil || math.Abs(float64(v[0])-.6) > .0001 {
		t.Fatal(v, err)
	}
	if Normalize([]float32{0}) == nil || Normalize([]float32{float32(math.Inf(1))}) == nil {
		t.Fatal("invalid vector accepted")
	}
}
func TestOfflineONNX(t *testing.T) {
	path := os.Getenv("EMBEDDING_TEST_CONFIG")
	if path == "" {
		t.Skip("set EMBEDDING_TEST_CONFIG for real offline ONNX inference")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var c Config
	if err = json.Unmarshal(raw, &c); err != nil {
		t.Fatal(err)
	}
	e, err := New(c)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	out, err := e.EmbedBatch(context.Background(), []string{"The cloud provider is AWS", "Amazon Web Services hosts our infrastructure", "A cat sleeps on the sofa"})
	if err != nil {
		t.Fatal(err)
	}
	dot := func(a, b []float32) float64 {
		x := 0.
		for i := range a {
			x += float64(a[i] * b[i])
		}
		return x
	}
	if dot(out[0], out[1]) <= dot(out[0], out[2]) {
		t.Fatal("semantic ordering failed")
	}
	for _, v := range out {
		if len(v) != c.Dims || math.Abs(dot(v, v)-1) > .001 {
			t.Fatal("invalid dimensions or normalization")
		}
	}
	v, _ := e.Embed(context.Background(), "The cloud provider is AWS")
	v[0] = 100
	fresh, _ := e.Embed(context.Background(), "The cloud provider is AWS")
	if fresh[0] == 100 {
		t.Fatal("cache memory escaped")
	}
}

func BenchmarkONNX(b *testing.B) {
	path := os.Getenv("EMBEDDING_TEST_CONFIG")
	if path == "" {
		b.Skip("set EMBEDDING_TEST_CONFIG")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		b.Fatal(err)
	}
	var c Config
	if err = json.Unmarshal(raw, &c); err != nil {
		b.Fatal(err)
	}
	c.CacheSize = 0
	e, err := New(c)
	if err != nil {
		b.Fatal(err)
	}
	defer e.Close()
	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, err = e.Embed(context.Background(), "Which cloud provider hosts our production application?"); err != nil {
			b.Fatal(err)
		}
	}
}
