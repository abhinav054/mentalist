// evaluate measures classification/grouping against explicit ground-truth labels.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"github.com/abhinav054/mentalist/embedding"
	"github.com/abhinav054/mentalist/internal/memory"
	"log"
	"os"
)

// sample is one labeled JSONL case for feedback classification or prompt grouping.
type sample struct {
	// Kind selects feedback or grouping evaluation.
	Kind string `json:"kind"`
	// Message is the user feedback text for a feedback case.
	Message string `json:"message"`
	// ExpectedType is the ground-truth feedback classification label.
	ExpectedType string `json:"expected_type"`
	// Left is the first prompt in a grouping case.
	Left string `json:"left"`
	// Right is the second prompt compared with Left.
	Right string `json:"right"`
	// LeftContext optionally supplies JSON grouping context for Left.
	LeftContext json.RawMessage `json:"left_context"`
	// RightContext optionally supplies JSON grouping context for Right.
	RightContext json.RawMessage `json:"right_context"`
	// Equivalent is the ground-truth label for whether the prompts should share a group.
	Equivalent bool `json:"equivalent"`
}

func main() {
	data := flag.String("data", "testdata/evaluation.jsonl", "labeled JSONL dataset")
	config := flag.String("embedding-config", "", "local embedding-only JSON config")
	threshold := flag.Float64("threshold", .8, "group equivalence cosine threshold")
	flag.Parse()
	if *config == "" || *threshold < 0 || *threshold > 1 {
		log.Fatal("embedding-config and a threshold between 0 and 1 required")
	}
	raw, err := os.ReadFile(*config)
	if err != nil {
		log.Fatal(err)
	}
	var c embedding.Config
	if err = json.Unmarshal(raw, &c); err != nil {
		log.Fatal(err)
	}
	e, err := embedding.New(c)
	if err != nil {
		log.Fatal(err)
	}
	defer e.Close()
	file, err := os.Open(*data)
	if err != nil {
		log.Fatal(err)
	}
	defer file.Close()
	report := map[string]any{"model_version": e.ModelVersion(), "threshold": *threshold}
	counts := map[string]int{"feedback_total": 0, "feedback_correct": 0, "grouping_total": 0, "grouping_correct": 0}
	scan := bufio.NewScanner(file)
	scan.Buffer(make([]byte, 4096), 1<<20)
	line := 0
	for scan.Scan() {
		line++
		var s sample
		if err = json.Unmarshal(scan.Bytes(), &s); err != nil {
			log.Fatalf("invalid labeled sample at line %d", line)
		}
		switch s.Kind {
		case "feedback":
			f, err := (memory.Rules{}).Classify(context.Background(), s.Message, "interaction", "answer")
			if err != nil {
				log.Fatal(err)
			}
			counts["feedback_total"]++
			if f.Type == s.ExpectedType {
				counts["feedback_correct"]++
			}
		case "grouping":
			vectors, err := e.EmbedBatch(context.Background(), []string{s.Left, s.Right})
			if err != nil {
				log.Fatal(err)
			}
			sim := 0.
			for i, v := range vectors[0] {
				sim += float64(v * vectors[1][i])
			}
			left := memory.InferSemantics(s.Left, s.LeftContext)
			right := memory.InferSemantics(s.Right, s.RightContext)
			matched := left.Key(s.Left) == right.Key(s.Right) && sim >= *threshold
			counts["grouping_total"]++
			if matched == s.Equivalent {
				counts["grouping_correct"]++
			}
		default:
			log.Fatalf("unsupported sample kind at line %d", line)
		}
	}
	if err = scan.Err(); err != nil {
		log.Fatal(err)
	}
	for k, v := range counts {
		report[k] = v
	}
	for _, kind := range []string{"feedback", "grouping"} {
		if counts[kind+"_total"] > 0 {
			report[kind+"_accuracy"] = float64(counts[kind+"_correct"]) / float64(counts[kind+"_total"])
		}
	}
	output, _ := json.MarshalIndent(report, "", "  ")
	fmt.Println(string(output))
}
