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

// TestFinishableVouched (libs#121): the vouched answer, ErrNoProbeVouched,
// is ErrNoProbe to every caller that does not opt in, Finishable among
// them; FinishableVouched accepts it, and only it, for a step its accept
// accepts, and says which steps it accepted so.
func TestFinishableVouched(t *testing.T) {
	a := res("arn:aws:sqs:us-west-2:1:lagotto-a", "lagotto-a")
	q := res("arn:aws:sqs:us-west-2:1:lagotto-q", "lagotto-q")
	b := res("arn:aws:sqs:us-west-2:1:lagotto-b", "lagotto-b")
	setup := func(answer error) (*footprint.Plan, *footprint.Result, *probing) {
		t.Helper()
		d := &probing{fakeDeleter: newDeleter(a, q, b), can: map[string]error{q.ARN: answer}}
		p, err := footprint.NewPlan(tool, patterns, []footprint.Resource{a, q, b})
		if err != nil {
			t.Fatal(err)
		}
		rep, _ := footprint.Execute(ctx, p, footprint.ModeReport, d, nil)
		return p, rep, d
	}
	var asked []string
	acceptAll := func(r footprint.Resource) error {
		asked = append(asked, r.ARN)
		return nil
	}

	if !errors.Is(footprint.ErrNoProbeVouched, footprint.ErrNoProbe) {
		t.Fatal("ErrNoProbeVouched does not wrap ErrNoProbe")
	}
	if errors.Is(footprint.ErrNoProbe, footprint.ErrNoProbeVouched) {
		t.Fatal("plain ErrNoProbe reads as vouched")
	}

	// Finishable, and FinishableVouched with no accept: refused, as ErrNoProbe.
	p, rep, d := setup(footprint.ErrNoProbeVouched)
	if err := footprint.Finishable(ctx, p, rep, d); !errors.Is(err, footprint.ErrNoProbe) || !strings.Contains(err.Error(), "cannot tell whether it may delete") {
		t.Errorf("Finishable over a vouched answer = %v, want it refused as ErrNoProbe", err)
	}
	if v, err := footprint.FinishableVouched(ctx, p, rep, d, nil); err == nil || v != nil {
		t.Errorf("FinishableVouched with no accept = %v, %v; want it refused", v, err)
	}

	// Opted in: accepted, alone or wrapped, and only that step, which accept
	// was asked about with its planned Resource.
	for _, answer := range []error{footprint.ErrNoProbeVouched, fmt.Errorf("sqs: %w", footprint.ErrNoProbeVouched)} {
		asked = nil
		p, rep, d = setup(answer)
		v, err := footprint.FinishableVouched(ctx, p, rep, d, acceptAll)
		if err != nil {
			t.Errorf("FinishableVouched over %q: %v", answer, err)
			continue
		}
		if fmt.Sprint(v) != "[1]" || p.Steps[1].Resource.ARN != q.ARN {
			t.Errorf("vouched %v, want [1] (%s)", v, q.ARN)
		}
		if fmt.Sprint(asked) != fmt.Sprint([]string{q.ARN}) {
			t.Errorf("accept asked about %v, want only the vouched step", asked)
		}
		if len(d.deletes()) != 0 {
			t.Error("FinishableVouched deleted")
		}
	}

	// accept refuses: the error wraps both its why and the vouched answer.
	p, rep, d = setup(footprint.ErrNoProbeVouched)
	whyNot := errors.New("its live tags fail the guard")
	v, err := footprint.FinishableVouched(ctx, p, rep, d, func(footprint.Resource) error { return whyNot })
	if err == nil || v != nil || !errors.Is(err, whyNot) || !errors.Is(err, footprint.ErrNoProbeVouched) || !strings.Contains(err.Error(), "its vouch is not accepted") {
		t.Errorf("accept refused: %v, %v", v, err)
	}

	// Every other answer is refused as Finishable refuses it, opted in or not.
	others := []struct {
		name   string
		answer error
		denied bool
	}{
		{"plain ErrNoProbe", footprint.ErrNoProbe, false},
		{"plain ErrNoProbe, wrapped", fmt.Errorf("s3: %w", footprint.ErrNoProbe), false},
		{"a denial", denied("sqs:DeleteQueue"), true},
		{"a denial beside the vouch", fmt.Errorf("%w: %w", footprint.ErrNoProbeVouched, permission.ErrDenied), true},
		{"cannot tell", errors.New("throttled"), false},
		{"the vouch joined with a cannot tell", errors.Join(footprint.ErrNoProbeVouched, errors.New("throttled")), false},
		{"the vouch beside a cannot tell", fmt.Errorf("%w; %w", footprint.ErrNoProbeVouched, errors.New("throttled")), false},
	}
	for _, c := range others {
		asked = nil
		p, rep, d = setup(c.answer)
		v, err := footprint.FinishableVouched(ctx, p, rep, d, acceptAll)
		switch {
		case err == nil || v != nil:
			t.Errorf("%s: accepted (%v)", c.name, v)
		case c.denied && (!permission.Denied(err) || !strings.Contains(err.Error(), "may not delete")):
			t.Errorf("%s: %v, want a denial", c.name, err)
		case !c.denied && (permission.Denied(err) || !strings.Contains(err.Error(), "cannot tell whether it may delete")):
			t.Errorf("%s: %v, want cannot tell", c.name, err)
		}
		if len(asked) != 0 {
			t.Errorf("%s: accept was asked about %v", c.name, asked)
		}
	}

	// A Deleter that is no Prober cannot vouch.
	p, rep, _ = setup(nil)
	if _, err := footprint.FinishableVouched(ctx, p, rep, newDeleter(a, q, b), acceptAll); !errors.Is(err, footprint.ErrNoProbe) {
		t.Errorf("no Prober = %v", err)
	}
	// A step that would not finish is refused before any probe.
	p, rep, d = setup(footprint.ErrNoProbeVouched)
	rep.Actions[2].Outcome = footprint.OutcomeFailed
	if _, err := footprint.FinishableVouched(ctx, p, rep, d, acceptAll); !errors.Is(err, footprint.ErrNotFinishable) {
		t.Errorf("a failed step = %v", err)
	}
}

func denied(what string) error { return fmt.Errorf("%s: %w", what, permission.ErrDenied) }
