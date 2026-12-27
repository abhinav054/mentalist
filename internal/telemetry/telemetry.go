package telemetry

import (
	"context"
	"encoding/json"
	"fmt"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	"io"
	"os"
	"runtime"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

var counters sync.Map

func Add(name string, n uint64) {
	v, _ := counters.LoadOrStore(name, &atomic.Uint64{})
	v.(*atomic.Uint64).Add(n)
}
func Span(ctx context.Context, name string) (context.Context, func()) {
	ctx, span := otel.Tracer("mentalist").Start(ctx, name)
	start := time.Now()
	return ctx, func() { span.End(); Add(name+"_total", 1); Add(name+"_nanoseconds_total", uint64(time.Since(start))) }
}
func Event(name string) { Add("memory_event_"+name+"_total", 1) }
func Write(w io.Writer) {
	names := []string{}
	counters.Range(func(k, v any) bool { names = append(names, k.(string)); return true })
	sort.Strings(names)
	for _, name := range names {
		v, _ := counters.Load(name)
		fmt.Fprintf(w, "# TYPE %s counter\n%s %d\n", name, name, v.(*atomic.Uint64).Load())
	}
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	fmt.Fprintf(w, "# TYPE memory_process_heap_bytes gauge\nmemory_process_heap_bytes %d\n# TYPE memory_process_goroutines gauge\nmemory_process_goroutines %d\n", mem.HeapAlloc, runtime.NumGoroutine())
}
func Init(ctx context.Context) (func(context.Context) error, error) {
	otel.SetTextMapPropagator(propagation.TraceContext{})
	if os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT") == "" {
		return func(context.Context) error { return nil }, nil
	}
	exporter, err := otlptracehttp.New(ctx)
	if err != nil {
		return nil, err
	}
	res := resource.NewWithAttributes("", attribute.String("service.name", "mentalist"))
	provider := sdktrace.NewTracerProvider(sdktrace.WithBatcher(exporter), sdktrace.WithResource(res), sdktrace.WithSampler(sdktrace.ParentBased(sdktrace.TraceIDRatioBased(.1))))
	otel.SetTracerProvider(provider)
	return provider.Shutdown, nil
}
func TraceID(ctx context.Context) string { return trace.SpanContextFromContext(ctx).TraceID().String() }

// WriteQuality exports measured accuracy only when an operator supplies a labeled evaluation report.
func WriteQuality(w io.Writer) {
	path := os.Getenv("QUALITY_REPORT")
	if path == "" {
		return
	}
	file, err := os.Open(path)
	if err != nil {
		return
	}
	defer file.Close()
	// report is the bounded JSON quality summary produced by the evaluation command.
	var report struct {
		// FeedbackTotal counts labeled feedback cases evaluated.
		FeedbackTotal int `json:"feedback_total"`
		// FeedbackCorrect counts feedback cases whose predicted type matched the label.
		FeedbackCorrect int `json:"feedback_correct"`
		// GroupingTotal counts labeled prompt-equivalence cases evaluated.
		GroupingTotal int `json:"grouping_total"`
		// GroupingCorrect counts grouping decisions that matched their labels.
		GroupingCorrect int `json:"grouping_correct"`
	}
	if json.NewDecoder(io.LimitReader(file, 4096)).Decode(&report) != nil {
		return
	}
	for _, item := range []struct {
		// name selects the Prometheus metric suffix for this evaluated task.
		name string
		// correct is the number of predictions agreeing with ground truth.
		// total is the number of labeled predictions for this task.
		correct, total int
	}{{"feedback_classification", report.FeedbackCorrect, report.FeedbackTotal}, {"semantic_grouping", report.GroupingCorrect, report.GroupingTotal}} {
		if item.total > 0 && item.correct >= 0 && item.correct <= item.total {
			fmt.Fprintf(w, "# TYPE memory_%s_accuracy gauge\nmemory_%s_accuracy %g\nmemory_%s_evaluation_samples %d\n", item.name, item.name, float64(item.correct)/float64(item.total), item.name, item.total)
		}
	}
}
