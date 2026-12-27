package memory

import (
	"context"
	"testing"
)

func TestExpandedFeedbackRules(t *testing.T) {
	cases := []struct {
		message, kind, replacement string
		temporal                   bool
	}{
		{"  EXACTLY!  ", "acceptance", "", false},
		{"That’s correct.", "acceptance", "", false},
		{"Thanks, that worked!", "acceptance", "", false},
		{"You're right!", "acceptance", "", false},
		{"That is wrong: PostgreSQL, not MySQL.", "explicit_correction", "PostgreSQL, not MySQL.", false},
		{"No, actually, use Azure.", "explicit_correction", "use Azure.", false},
		{"The correct value is: 42", "explicit_correction", "42", false},
		{"Correction: We now use Azure.", "explicit_correction", "We now use Azure.", true},
		{"Small correction: the port is 5432.", "partial_correction", "the port is 5432.", false},
		{"Mostly correct, but the region is EU.", "partial_correction", "the region is EU.", false},
		{"Correction:", "disagreement", "", false},
		{"Partially incorrect:", "disagreement", "", false},
		{"That's wrong", "disagreement", "", false},
		{"We have switched to PostgreSQL.", "state_update", "We have switched to PostgreSQL.", true},
		{"My preference is now dark mode.", "preference_update", "My preference is now dark mode.", true},
		{"Could you explain that?", "clarification", "", false},
		{"Please try again.", "regenerate", "", false},
		{"Make it shorter.", "formatting", "", false},
		{"Put this in a table.", "formatting", "", false},
		{"For context: this runs on Linux.", "additional_context", "", false},
		{"Yes, but the port is wrong.", "partial_correction", "the port is wrong.", false},
		{"No, thanks.", "unrelated", "", false},
		{"Yes, can you explain why?", "unrelated", "", false},
		{"We now use PostgreSQL?", "unrelated", "", false},
		{"I now prefer dark mode?", "unrelated", "", false},
		{"Correction: should we use Azure?", "unrelated", "", false},
		{"If we migrated to Azure, what changes?", "unrelated", "", false},
		{"Yesterday we discussed migrating.", "unrelated", "", false},
		{"correctional facilities", "unrelated", "", false},
		{"", "unrelated", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.message, func(t *testing.T) {
			f, err := (Rules{}).Classify(context.Background(), tc.message, "interaction", "answer")
			if err != nil {
				t.Fatal(err)
			}
			if f.Type != tc.kind || f.Replacement != tc.replacement || f.Temporal != tc.temporal {
				t.Fatalf("got %+v; want %s, %q, temporal=%v", f, tc.kind, tc.replacement, tc.temporal)
			}
			if f.Message != tc.message || f.Interaction != "interaction" || f.Answer != "answer" {
				t.Fatalf("lost source identity: %+v", f)
			}
		})
	}
}
