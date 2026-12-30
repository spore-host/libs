package lastmile

import (
	"errors"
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

func TestResidueLeftHelpers(t *testing.T) {
	arn := "arn:aws:iam::123456789012:role/x"
	left := &footprint.Result{Mode: footprint.ModeReap, Actions: []footprint.Action{
		{ARN: arn, Outcome: footprint.OutcomeFailed},
		{Name: "gone", Outcome: footprint.OutcomeGone},
	}}
	if got, want := residueLeftBy(left), arn+" "+string(footprint.OutcomeFailed); got != want {
		t.Errorf("residueLeftBy names a step with no name %q, want %q", got, want)
	}
	if got := residueLeftBy(&footprint.Result{Mode: footprint.ModeReap, Actions: []footprint.Action{
		{Name: "x", Outcome: footprint.OutcomeWouldDelete}}}); got == "" {
		t.Error("a reap's would-delete counts as removed")
	}

	done := &footprint.Result{Mode: footprint.ModeReap, Actions: []footprint.Action{{Name: "x", Outcome: footprint.OutcomeDeleted}}}
	for _, c := range []struct {
		res  *footprint.Result
		err  error
		want string
	}{
		{left, errors.New("boom"), arn + " " + string(footprint.OutcomeFailed)},
		{done, errors.New("boom"), "not all removed: boom"},
		{nil, errors.New("boom"), "not all removed: boom"},
		{done, nil, "not all removed"},
		{nil, nil, "not all removed"},
	} {
		if got := notAllRemoved(c.res, c.err); got != c.want {
			t.Errorf("notAllRemoved(%v, %v) = %q, want %q", c.res, c.err, got, c.want)
		}
	}
}
