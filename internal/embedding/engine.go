// Package embedding implements offline BERT WordPiece inference using embedded ONNX Runtime.
package embedding

import (
	"bufio"
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/abhinav054/mentalist/internal/telemetry"
	ort "github.com/yalue/onnxruntime_go"
	"golang.org/x/text/unicode/norm"
	"io"
	"math"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
)

// Config selects verified local model artifacts, preprocessing, inference limits, and execution provider.
type Config struct {
	// CUDA enables the CUDA execution provider instead of relying on CPU defaults.
	CUDA bool `json:"cuda"`
	// CUDAOptions maps CUDA provider option names to their string values.
	CUDAOptions map[string]string `json:"cuda_options,omitempty"`
	// Library is the ONNX Runtime shared-library path.
	Library string `json:"library"`
	// Model is the local float32 ONNX encoder artifact path.
	Model string `json:"model"`
	// Vocabulary is the matching uncased BERT WordPiece vocabulary path.
	Vocabulary string `json:"vocabulary"`
	// ModelSHA256 is the required 64-character model artifact checksum.
	ModelSHA256 string `json:"model_sha256"`
	// VocabularySHA256 is the required 64-character vocabulary artifact checksum.
	VocabularySHA256 string `json:"vocabulary_sha256"`
	// Version is the immutable model/preprocessing identity used to isolate vector comparisons.
	Version string `json:"version"`
	// Dims is the output vector width, restricted to 1–2000 for vector indexing.
	Dims int `json:"dimensions"`
	// MaxTokens bounds tokens including CLS and SEP, from 2 through 512.
	MaxTokens int `json:"max_tokens"`
	// Workers bounds simultaneous inference batches, from 1 through 64.
	Workers int `json:"workers"`
	// CacheSize bounds cached vectors by entry count; zero disables caching.
	CacheSize int `json:"cache_size"`
	// BatchSize bounds texts in one inference batch, from 1 through 128.
	BatchSize int `json:"batch_size"`
	// Output names the float32 ONNX output tensor to pool or normalize.
	Output string `json:"output"`
	// TokenTypes includes the token_type_ids input when the encoder requires it.
	TokenTypes bool `json:"token_types"`
}

// entry is one LRU cache item containing a hashed input key and an owned vector.
type entry struct {
	// key is the SHA256 digest of the input text, not the raw text.
	key string
	// vector is the cached normalized embedding, copied before returning to callers.
	vector []float32
}

// Engine reuses a local ONNX session with bounded concurrency and a normalized-vector cache.
// Close only after embedding requests have stopped.
type Engine struct {
	// cfg is the validated startup configuration.
	cfg Config
	// vocab maps WordPiece token strings to their integer model IDs.
	vocab map[string]int64
	// session is the shared in-process ONNX inference session.
	session *ort.DynamicAdvancedSession
	// slots is the semaphore limiting concurrent inference batches.
	slots chan struct{}
	// mu protects the cache map and its LRU ordering.
	mu sync.Mutex
	// cache maps hashed text keys to LRU list elements.
	cache map[string]*list.Element
	// lru orders entries from most recently to least recently used.
	lru *list.List
	// Calls counts texts processed by acquired inference batches, including failed attempts.
	Calls atomic.Uint64
	// Nanos accumulates batch-processing nanoseconds after acquiring a worker slot.
	Nanos atomic.Uint64
	// Hits counts single-text requests served from the cache.
	Hits atomic.Uint64
	// runtimeOwned records whether Close must destroy the process-wide ONNX environment.
	runtimeOwned bool
}

func Verify(path, want string) error {
	if len(want) != 64 {
		return errors.New("SHA256 checksum is required")
	}
	f, e := os.Open(path)
	if e != nil {
		return e
	}
	defer f.Close()
	h := sha256.New()
	if _, e = io.Copy(h, f); e != nil {
		return e
	}
	if hex.EncodeToString(h.Sum(nil)) != strings.ToLower(want) {
		return fmt.Errorf("artifact checksum mismatch: %s", path)
	}
	return nil
}
func New(c Config) (*Engine, error) {
	if c.Dims < 1 || c.Dims > 2000 || c.MaxTokens < 2 || c.MaxTokens > 512 || c.Workers < 1 || c.Workers > 64 || c.CacheSize < 0 || c.BatchSize < 1 || c.BatchSize > 128 || c.Version == "" || c.Output == "" {
		return nil, errors.New("invalid embedding configuration")
	}
	if e := Verify(c.Model, c.ModelSHA256); e != nil {
		return nil, e
	}
	if e := Verify(c.Vocabulary, c.VocabularySHA256); e != nil {
		return nil, e
	}
	f, e := os.Open(c.Vocabulary)
	if e != nil {
		return nil, e
	}
	defer f.Close()
	v := map[string]int64{}
	scan := bufio.NewScanner(f)
	for scan.Scan() {
		v[scan.Text()] = int64(len(v))
	}
	if e = scan.Err(); e != nil {
		return nil, e
	}
	for _, token := range []string{"[PAD]", "[UNK]", "[CLS]", "[SEP]"} {
		if _, ok := v[token]; !ok {
			return nil, fmt.Errorf("vocabulary missing %s", token)
		}
	}
	ort.SetSharedLibraryPath(c.Library)
	if e = ort.InitializeEnvironment(); e != nil {
		return nil, e
	}
	inputs := []string{"input_ids", "attention_mask"}
	if c.TokenTypes {
		inputs = append(inputs, "token_type_ids")
	}
	opts, e := ort.NewSessionOptions()
	if e != nil {
		ort.DestroyEnvironment()
		return nil, e
	}
	defer opts.Destroy()
	if e = opts.SetIntraOpNumThreads(1); e != nil {
		ort.DestroyEnvironment()
		return nil, e
	}
	if c.CUDA {
		gpu, err := ort.NewCUDAProviderOptions()
		if err != nil {
			ort.DestroyEnvironment()
			return nil, err
		}
		defer gpu.Destroy()
		if err = gpu.Update(c.CUDAOptions); err != nil {
			ort.DestroyEnvironment()
			return nil, err
		}
		if err = opts.AppendExecutionProviderCUDA(gpu); err != nil {
			ort.DestroyEnvironment()
			return nil, err
		}
	}
	s, e := ort.NewDynamicAdvancedSession(c.Model, inputs, []string{c.Output}, opts)
	if e != nil {
		ort.DestroyEnvironment()
		return nil, e
	}
	eng := &Engine{cfg: c, vocab: v, session: s, slots: make(chan struct{}, c.Workers), cache: map[string]*list.Element{}, lru: list.New(), runtimeOwned: true}
	if _, e = eng.Embed(context.Background(), "startup health check"); e != nil {
		eng.Close()
		return nil, e
	}
	return eng, nil
}
func (e *Engine) Close() {
	if e.session != nil {
		e.session.Destroy()
	}
	if e.runtimeOwned {
		ort.DestroyEnvironment()
	}
}
func (e *Engine) Dimensions() int      { return e.cfg.Dims }
func (e *Engine) ModelVersion() string { return e.cfg.Version }
func (e *Engine) HealthCheck(ctx context.Context) error {
	_, err := e.Embed(ctx, "startup health check")
	return err
}
func basic(s string) []string {
	s = norm.NFD.String(strings.ToLower(s))
	var b strings.Builder
	for _, r := range s {
		switch {
		case unicode.Is(unicode.Mn, r):
			continue
		case unicode.IsControl(r) && !unicode.IsSpace(r):
			continue
		case unicode.IsSpace(r):
			b.WriteByte(' ')
		case unicode.IsPunct(r) || unicode.IsSymbol(r) || (r >= 0x4e00 && r <= 0x9fff):
			b.WriteByte(' ')
			b.WriteRune(r)
			b.WriteByte(' ')
		default:
			b.WriteRune(r)
		}
	}
	return strings.Fields(b.String())
}
func (e *Engine) tokenize(s string) []int64 {
	ids := []int64{e.vocab["[CLS]"]}
	for _, word := range basic(s) {
		r := []rune(word)
		pieces := []int64{}
		bad := len(r) > 100
		for start := 0; start < len(r) && !bad; {
			end := len(r)
			found := false
			for end > start {
				part := string(r[start:end])
				if start > 0 {
					part = "##" + part
				}
				if id, ok := e.vocab[part]; ok {
					pieces = append(pieces, id)
					found = true
					break
				}
				end--
			}
			if !found {
				bad = true
				break
			}
			start = end
		}
		if bad {
			pieces = []int64{e.vocab["[UNK]"]}
		}
		for _, id := range pieces {
			if len(ids) >= e.cfg.MaxTokens-1 {
				break
			}
			ids = append(ids, id)
		}
		if len(ids) >= e.cfg.MaxTokens-1 {
			break
		}
	}
	return append(ids, e.vocab["[SEP]"])
}
func (e *Engine) Embed(ctx context.Context, s string) ([]float32, error) {
	digest := sha256.Sum256([]byte(s))
	cacheKey := hex.EncodeToString(digest[:])
	e.mu.Lock()
	if v := e.cache[cacheKey]; v != nil {
		e.lru.MoveToFront(v)
		out := append([]float32(nil), v.Value.(entry).vector...)
		e.mu.Unlock()
		e.Hits.Add(1)
		telemetry.Add("memory_embedding_cache_hits_total", 1)
		return out, nil
	}
	e.mu.Unlock()
	vs, err := e.EmbedBatch(ctx, []string{s})
	if err != nil {
		return nil, err
	}
	return vs[0], nil
}
func (e *Engine) EmbedBatch(ctx context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, 0, len(texts))
	for start := 0; start < len(texts); start += e.cfg.BatchSize {
		end := min(start+e.cfg.BatchSize, len(texts))
		v, err := e.batch(ctx, texts[start:end])
		if err != nil {
			return nil, err
		}
		out = append(out, v...)
	}
	return out, nil
}
func (e *Engine) batch(ctx context.Context, texts []string) ([][]float32, error) {
	ctx, done := telemetry.Span(ctx, "memory_embedding")
	defer done()
	telemetry.Add("memory_embedding_texts_total", uint64(len(texts)))
	select {
	case e.slots <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-e.slots }()
	start := time.Now()
	defer func() { e.Calls.Add(uint64(len(texts))); e.Nanos.Add(uint64(time.Since(start))) }()
	tokens := make([][]int64, len(texts))
	width := 0
	for i, s := range texts {
		tokens[i] = e.tokenize(s)
		width = max(width, len(tokens[i]))
	}
	ids := make([]int64, len(texts)*width)
	mask := make([]int64, len(ids))
	types := make([]int64, len(ids))
	for i, t := range tokens {
		for j := 0; j < width; j++ {
			ids[i*width+j] = e.vocab["[PAD]"]
		}
		copy(ids[i*width:], t)
		for j := range t {
			mask[i*width+j] = 1
		}
	}
	shape := ort.NewShape(int64(len(texts)), int64(width))
	in := []ort.Value{}
	defer func() {
		for _, v := range in {
			v.Destroy()
		}
	}()
	for _, data := range [][]int64{ids, mask} {
		v, err := ort.NewTensor(shape, data)
		if err != nil {
			return nil, err
		}
		in = append(in, v)
	}
	if e.cfg.TokenTypes {
		v, err := ort.NewTensor(shape, types)
		if err != nil {
			return nil, err
		}
		in = append(in, v)
	}
	outputs := []ort.Value{nil}
	if err := e.session.Run(in, outputs); err != nil {
		return nil, err
	}
	defer outputs[0].Destroy()
	tensor, ok := outputs[0].(*ort.Tensor[float32])
	if !ok {
		return nil, errors.New("model output must be float32")
	}
	dims := tensor.GetShape()
	data := tensor.GetData()
	out := make([][]float32, len(texts))
	if !(len(dims) == 3 && int(dims[0]) == len(texts) && int(dims[1]) == width && int(dims[2]) == e.cfg.Dims) && !(len(dims) == 2 && int(dims[0]) == len(texts) && int(dims[1]) == e.cfg.Dims) {
		return nil, fmt.Errorf("unsupported model output shape: %v", dims)
	}
	for i := range texts {
		v := make([]float32, e.cfg.Dims)
		if len(dims) == 2 {
			copy(v, data[i*e.cfg.Dims:(i+1)*e.cfg.Dims])
		} else {
			for j := range tokens[i] {
				for d := range v {
					v[d] += data[(i*width+j)*e.cfg.Dims+d] / float32(len(tokens[i]))
				}
			}
		}
		if err := Normalize(v); err != nil {
			return nil, err
		}
		out[i] = v
		e.mu.Lock()
		if e.cfg.CacheSize > 0 {
			digest := sha256.Sum256([]byte(texts[i]))
			cacheKey := hex.EncodeToString(digest[:])
			if old := e.cache[cacheKey]; old != nil {
				e.lru.Remove(old)
			}
			e.cache[cacheKey] = e.lru.PushFront(entry{cacheKey, append([]float32(nil), v...)})
			for e.lru.Len() > e.cfg.CacheSize {
				last := e.lru.Back()
				delete(e.cache, last.Value.(entry).key)
				e.lru.Remove(last)
			}
		}
		e.mu.Unlock()
	}
	return out, ctx.Err()
}
func Normalize(v []float32) error {
	sum := 0.
	for _, x := range v {
		if math.IsNaN(float64(x)) || math.IsInf(float64(x), 0) {
			return errors.New("non-finite embedding")
		}
		sum += float64(x) * float64(x)
	}
	if sum == 0 {
		return errors.New("zero embedding")
	}
	n := math.Sqrt(sum)
	for i := range v {
		v[i] = float32(float64(v[i]) / n)
	}
	return nil
}

// ValidateModelMetadata prevents accidentally comparing same-version embeddings produced by different artifacts/preprocessing.
func (e *Engine) ValidateModelMetadata(raw []byte) error {
	var registered Config
	if err := json.Unmarshal(raw, &registered); err != nil {
		return err
	}
	c := e.cfg
	if registered.Version != c.Version || registered.ModelSHA256 != c.ModelSHA256 || registered.VocabularySHA256 != c.VocabularySHA256 || registered.Dims != c.Dims || registered.MaxTokens != c.MaxTokens || registered.Output != c.Output || registered.TokenTypes != c.TokenTypes {
		return errors.New("registered model artifacts or preprocessing differ; use a new immutable version and prepare it")
	}
	return nil
}
