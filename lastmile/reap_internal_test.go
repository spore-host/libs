package lastmile

import (
	"testing"

	"github.com/spore-host/libs/footprint"
)

func TestReapHelpers(t *testing.T) {
	if got := joinDetail("", "b"); got != "b" {
		t.Errorf("joinDetail: %q", got)
	}
	if got := joinDetail("a", "b"); got != "a; b" {
		t.Errorf("joinDetail: %q", got)
	}
	for in, want := range map[string]string{"finished: x": "finished", "released x": "released", "suspended": "suspended"} {
		if got := firstWord(in); got != want {
			t.Errorf("firstWord(%q) = %q", in, got)
		}
	}
	if !complete(nil, nil) || !complete(&footprint.Plan{}, nil) {
		t.Error("an empty plan is not complete")
	}
	if complete(&footprint.Plan{Steps: []footprint.Step{{}}}, nil) {
		t.Error("a plan with no result is complete")
	}
}
