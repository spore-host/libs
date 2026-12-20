package footprint_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/spore-host/libs/footprint"
	"github.com/spore-host/libs/permission"
)

// probing is fakeDeleter with a Prober: can answers CanDelete per ARN (nil
// when unset), and every call is recorded, so a test sees that CanDelete
// never deletes.
type probing struct {
	*fakeDeleter
	can map[string]error
}

func (p *probing) CanDelete(_ context.Context, r footprint.Resource) error {
	p.calls = append(p.calls, "probe "+r.ARN)
	return p.can[r.ARN]
}

func TestCanDelete(t *testing.T) {
	r := res("arn:aws:sqs:us-west-2:1:lagotto-q", "lagotto-q")
	if err := footprint.CanDelete(ctx, newDeleter(r), r); !errors.Is(err, footprint.ErrNoProbe) {
		t.Errorf("a Deleter that is not a Prober = %v, want ErrNoProbe", err)
	}
	p := &probing{fakeDeleter: newDeleter(r), can: map[string]error{}}
	if err := footprint.CanDelete(ctx, p, r); err != nil {
		t.Errorf("CanDelete = %v", err)
	}
	if len(p.deletes()) != 0 {
		t.Error("CanDelete deleted")
	}
	// ByType dispatches, and a type with no Prober cannot tell.
	plain := r
	plain.Type, plain.ARN = "AWS::SNS::Topic", "arn:aws:sns:us-west-2:1:lagotto-t"
	b := footprint.ByType{r.Type: p, plain.Type: newDeleter(plain)}
	if err := footprint.CanDelete(ctx, b, r); err != nil {
		t.Errorf("ByType, a Prober: %v", err)
	}
	if err := footprint.CanDelete(ctx, b, plain); !errors.Is(err, footprint.ErrNoProbe) {
		t.Errorf("ByType, no Prober: %v", err)
	}
	other := r
	other.Type = "AWS::Lambda::Function"
	if err := footprint.CanDelete(ctx, b, other); err == nil || !strings.Contains(err.Error(), "no deleter") {
		t.Errorf("ByType, no deleter: %v", err)
	}
}

func TestFinishable(t *testing.T) {
	a := res("arn:aws:sqs:us-west-2:1:lagotto-a", "lagotto-a")
	b := res("arn:aws:sqs:us-west-2:1:lagotto-b", "lagotto-b")
	legacy := res("arn:aws:sqs:us-west-2:1:lagotto-old", "lagotto-old")
	legacy.Ownership = footprint.OwnershipLegacyName
	gone := res("arn:aws:sqs:us-west-2:1:lagotto-gone", "lagotto-gone")
	setup := func(mod func(d *probing)) (*footprint.Plan, *footprint.Result, *probing) {
		t.Helper()
		d := &probing{fakeDeleter: newDeleter(a, b, legacy), can: map[string]error{}}
		if mod != nil {
			mod(d)
		}
		p, err := footprint.NewPlan(tool, patterns, []footprint.Resource{a, b, legacy, gone})
		if err != nil {
			t.Fatal(err)
		}
		rep, _ := footprint.Execute(ctx, p, footprint.ModeReport, d, nil)
		return p, rep, d
	}

	p, rep, d := setup(nil)
	if err := footprint.Finishable(ctx, p, rep, d); err != nil {
		t.Fatalf("would-delete, kept (legacy) and gone: %v", err)
	}
	var probed []string
	for _, c := range d.calls {
		if strings.HasPrefix(c, "probe ") {
			probed = append(probed, strings.TrimPrefix(c, "probe "))
		}
	}
	if fmt.Sprint(probed) != fmt.Sprint([]string{a.ARN, b.ARN}) {
		t.Errorf("probed %v, want each would-delete once (not the kept or gone one)", probed)
	}
	if len(d.deletes()) != 0 {
		t.Error("Finishable deleted")
	}

	p, rep, d = setup(func(d *probing) { d.can[b.ARN] = fmt.Errorf("iam: %w", permission.ErrDenied) })
	if err := footprint.Finishable(ctx, p, rep, d); !permission.Denied(err) || !strings.Contains(err.Error(), "may not delete") {
		t.Errorf("a denied delete = %v", err)
	}
	p, rep, d = setup(func(d *probing) { d.can[a.ARN] = errors.New("throttled") })
	if err := footprint.Finishable(ctx, p, rep, d); err == nil || permission.Denied(err) || !strings.Contains(err.Error(), "cannot tell") {
		t.Errorf("a probe that cannot tell = %v", err)
	}
	p, rep, _ = setup(nil)
	if err := footprint.Finishable(ctx, p, rep, newDeleter(a, b)); !errors.Is(err, footprint.ErrNoProbe) {
		t.Errorf("no Prober = %v", err)
	}

	// A step that would not end done: refused (in use), failed.
	p, rep, d = setup(func(d *probing) {
		r := d.live[a.ARN]
		r.Class = footprint.ClassActive
		d.live[a.ARN] = r
	})
	if err := footprint.Finishable(ctx, p, rep, d); !errors.Is(err, footprint.ErrNotFinishable) || !strings.Contains(err.Error(), "refused") {
		t.Errorf("a step in use = %v", err)
	}
	p, rep, d = setup(func(d *probing) { d.describeErr[b.ARN] = errors.New("boom") })
	if err := footprint.Finishable(ctx, p, rep, d); !errors.Is(err, footprint.ErrNotFinishable) || !strings.Contains(err.Error(), "boom") {
		t.Errorf("a failed step = %v", err)
	}

	// Misuse.
	p, rep, d = setup(nil)
	if err := footprint.Finishable(ctx, nil, rep, d); !errors.Is(err, footprint.ErrNotFinishable) {
		t.Error("nil plan")
	}
	reaped := *rep
	reaped.Mode = footprint.ModeReap
	if err := footprint.Finishable(ctx, p, &reaped, d); !errors.Is(err, footprint.ErrNotFinishable) {
		t.Error("a reap-mode result")
	}
	short := *rep
	short.Actions = short.Actions[:1]
	if err := footprint.Finishable(ctx, p, &short, d); !errors.Is(err, footprint.ErrNotFinishable) {
		t.Error("a result of another plan")
	}
	if err := footprint.Finishable(ctx, p, rep, nil); !errors.Is(err, footprint.ErrNotFinishable) {
		t.Error("no deleter")
	}
}
