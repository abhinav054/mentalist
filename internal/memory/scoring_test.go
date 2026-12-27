package memory

import (
	"context"
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"
)

func TestScoring(t *testing.T) {
	c := DefaultConfig()
	now := time.Now()
	s := NewState(c, now)
	if s.Confidence != .5 {
		t.Fatal(s)
	}
	_, err := s.Apply(c, Feedback{Type: "acceptance", Session: "one", Interaction: "a"}, now, false)
	if err != nil || s.Confidence <= .5 || s.Status != "active" {
		t.Fatal(s, err)
	}
	old := s.Positive
	s.Apply(c, Feedback{Type: "acceptance", Session: "one", Interaction: "a"}, now, false)
	if s.Positive != old {
		t.Fatal("duplicate acceptance")
	}
	for i := 0; i < 100; i++ {
		s.Apply(c, Feedback{Type: "consistent", Session: "one"}, now, false)
	}
	if s.Positive > c.SessionCap {
		t.Fatal("session cap")
	}
	s.Apply(c, Feedback{Type: "explicit_correction", Confidence: 1, Session: "one"}, now, false)
	if s.Status != "downgraded" {
		t.Fatal("correction must immediately override strength")
	}
	old = s.Positive
	s.Apply(c, Feedback{Type: "acceptance", Session: "two"}, now, false)
	if s.Positive != old {
		t.Fatal("corrected answer reinforced")
	}
}
func TestDelayedCorrection(t *testing.T) {
	c := DefaultConfig()
	s := NewState(c, time.Now())
	s.Apply(c, Feedback{Type: "implicit", Session: "s", Interaction: "i"}, time.Now(), false)
	if s.Positive != .25 {
		t.Fatal(s)
	}
	s.Apply(c, Feedback{Type: "explicit_correction", Confidence: 1, Session: "s", Interaction: "i"}, time.Now(), false)
	if s.Positive != 0 || s.ImplicitCount != 0 {
		t.Fatal("implicit evidence not reversed", s)
	}
}
func TestNoFeedbackAndWeakLoops(t *testing.T) {
	c := DefaultConfig()
	s := NewState(c, time.Now())
	for _, kind := range []string{"clarification", "formatting", "regenerate", "additional_context", "unrelated"} {
		s.Apply(c, Feedback{Type: kind}, time.Now(), false)
	}
	if s.Confidence != .5 {
		t.Fatal(s)
	}
	s.Apply(c, Feedback{Type: "implicit", Session: "s", Interaction: "i"}, time.Now(), true)
	if math.Abs(s.Positive-.025) > .00001 || s.Status != "provisional" {
		t.Fatal(s)
	}
	s.Apply(c, Feedback{Type: "partial_correction", Replacement: "region only", Confidence: 1}, time.Now(), false)
	if s.Status != "disputed" || len(s.PartialCorrections) != 1 || s.SupersededBy != "" {
		t.Fatal(s)
	}
}
func TestIntentConstraints(t *testing.T) {
	a := Semantics{Intent: "deploy", Entities: map[string]string{"app": "one"}, Constraints: map[string]string{"region": "eu"}}
	b := Semantics{Intent: "deploy", Entities: map[string]string{"app": "one"}, Constraints: map[string]string{"region": "us"}}
	if a.Key("deploy") == b.Key("deploy") {
		t.Fatal("constraint collision")
	}
	if (Semantics{}).Key("use aws") == (Semantics{}).Key("do not use aws") {
		t.Fatal("negation lost")
	}
}
func TestFeedbackRules(t *testing.T) {
	for message, kind := range map[string]string{"yes": "acceptance", "That's incorrect. Azure": "explicit_correction", "Why did you choose this?": "clarification", "What about storage?": "unrelated", "I disagree": "disagreement"} {
		f, err := (Rules{}).Classify(context.Background(), message, "i", "a")
		if err != nil || f.Type != kind {
			t.Fatalf("%s: %+v %v", message, f, err)
		}
	}
}
func TestIsolationScopes(t *testing.T) {
	p := Principal{Tenant: "t", User: "u", Agent: "a", Grants: map[string][]string{"workspace": {"w"}}}
	for _, tc := range []struct {
		s, k string
		ok   bool
	}{{"user", "u", true}, {"user", "other", false}, {"session", "s", true}, {"organization", "t", false}, {"workspace", "w", true}, {"agent", "other", false}} {
		if p.Authorized(tc.s, tc.k, "s") != tc.ok {
			t.Fatal(tc)
		}
	}
}
func TestRankingAndReplayState(t *testing.T) {
	c := DefaultConfig()
	s := NewState(c, time.Now())
	b := Rank(c, s, .1, 1, time.Now())
	if b.Similarity != .1 {
		t.Fatal(b)
	}
	s.SupersededBy = "new"
	s.Status = "superseded"
	if Rank(c, s, 1, 1, time.Now()).Total >= 0 {
		t.Fatal("supersession penalty")
	}
	raw, _ := json.Marshal(s)
	var restored State
	if err := json.Unmarshal(raw, &restored); err != nil || restored.SupersededBy != "new" {
		t.Fatal(err)
	}
}
func BenchmarkScoring(b *testing.B) {
	c := DefaultConfig()
	now := time.Now()
	for i := 0; i < b.N; i++ {
		s := NewState(c, now)
		s.Apply(c, Feedback{Type: "acceptance", Session: "s", Interaction: "i"}, now, false)
		Rank(c, s, .95, 1, now)
	}
}

func TestSemanticKeysAreBoundedAndPreserveFallbackConstraints(t *testing.T) {
	a := Semantics{Context: strings.Repeat("long conversation ", 10000), Constraints: map[string]string{"region": "eu"}}
	b := a
	b.Constraints = map[string]string{"region": "us"}
	if len(a.Key("deploy")) != 64 || a.Key("deploy") == b.Key("deploy") {
		t.Fatal("semantic key omitted constraints or exceeded fixed index size")
	}
}

func TestAutomaticFeedbackForms(t *testing.T) {
	for message, expected := range map[string]string{"Correction: Azure.": "explicit_correction", "We migrated to Azure.": "state_update", "We now use AWS?": "unrelated", "I now prefer dark mode.": "preference_update", "Yes, that's correct": "acceptance", "That's incorrect.": "disagreement"} {
		f, err := (Rules{}).Classify(context.Background(), message, "i", "a")
		if err != nil || f.Type != expected {
			t.Errorf("%s: %+v %v", message, f, err)
		}
		if message == "Correction: Azure." && f.Replacement != "Azure." {
			t.Fatal("replacement text lost", f)
		}
	}
}
func TestInternalSemanticInference(t *testing.T) {
	for _, prompt := range []string{"Which cloud provider do we use?", "What cloud platform do we use?", "Which database stores orders?", "What is my preferred language?"} {
		inferred := InferSemantics(prompt, nil)
		if inferred.Intent != "" || inferred.Key(prompt) != (Semantics{}).Key(prompt) {
			t.Fatalf("unexpected domain inference for %q: %+v", prompt, inferred)
		}
	}
	a := InferSemantics("question", []byte(`{"project":"a"}`))
	b := InferSemantics("question", []byte(`{"project":"b"}`))
	if a.Key("question") == b.Key("question") {
		t.Fatal("context lost")
	}
}

func TestCanonicalPreservesMeaning(t *testing.T) {
	for _, pair := range [][2]string{
		{"US", "us"}, {"Ready?", "Ready."}, {"C++", "C"},
		{"use X", "do not use X"}, {"10", "100"},
		{"We migrated to X", "X"}, {"We now use X", "X"},
		{"Amazon Web Services", "AWS"}, {"a  b", "a b"},
		{"Which cloud provider do we use?", "What cloud platform do we use?"},
	} {
		if Canonical(pair[0]) == Canonical(pair[1]) {
			t.Errorf("merged %q and %q", pair[0], pair[1])
		}
		if (Semantics{}).Key(pair[0]) == (Semantics{}).Key(pair[1]) {
			t.Errorf("same prompt identity: %q and %q", pair[0], pair[1])
		}
	}
	if Canonical("  cafe\u0301\n") != "café" {
		t.Fatal("Unicode/outer whitespace normalization failed")
	}
}
