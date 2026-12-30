package footprint

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/spore-host/libs/permission"
)

// Prober is what a Deleter implements to say, before a teardown is claimed,
// whether the caller's own credentials may delete a resource (libs#79): the
// "can it finish?" check of a teardown that must not take a lease it cannot
// carry to the end.
//
// CanDelete must change nothing. It sends each call Delete would make in a
// form that cannot change anything once IAM has let it through (package
// permission): a dry run, a conditional write that cannot apply, or the call
// on a name that cannot exist (permission.ProbeName), never the call on r
// itself. It returns nil when every one was authorized, an error wrapping
// permission.ErrDenied when IAM refused one, and any other error when it
// cannot tell. Every error means "do not claim".
//
// A delete with no such form (SQS has no dry run and no conditional delete)
// cannot be probed: CanDelete then returns ErrNoProbe, or ErrNoProbeVouched
// when the Deleter vouches that its Delete fails on a refusal rather than
// reporting it as not found (libs#121).
type Prober interface {
	CanDelete(ctx context.Context, r Resource) error
}

// ErrNoProbe is CanDelete's answer for a Deleter that is not a Prober (or a
// ByType with no Prober for the type), and a Prober's for a delete it cannot
// probe: it cannot tell.
var ErrNoProbe = errors.New("footprint: the deleter cannot check its permissions without deleting")

// ErrNoProbeVouched is a Prober's answer for a delete it cannot probe, from a
// Deleter that vouches for that delete's failures (libs#121): its Delete never
// reports a refusal, or a resource its caller cannot reach, as not found
// (ErrNotFound). A delete IAM refuses then fails its step (Execute records it
// failed, and a teardown does not count it complete) instead of reading gone.
// Only a Deleter that has made sure of that for the resource's type returns
// it: an SQS Deleter that confirms each "does not exist" against ListQueues
// may (calque#281); one that takes SQS's answer as it comes may not, since
// SQS answers a queue its caller may not reach as one that does not exist.
//
// It wraps ErrNoProbe: errors.Is(err, ErrNoProbe) holds for it, and every
// caller that refuses ErrNoProbe, Finishable among them, refuses it too.
// Only FinishableVouched accepts it, and only for a step its caller accepts.
// Return it alone, or wrapped (fmt.Errorf("...: %w", ErrNoProbeVouched)), not
// joined with another answer: an error that also carries a denial or a
// "cannot tell" is not the vouched answer, and FinishableVouched refuses it.
var ErrNoProbeVouched = fmt.Errorf("%w, and vouches that its delete never reports a refusal as not found", ErrNoProbe)

// CanDelete asks d whether the caller may delete r (Prober). A Deleter that is
// not a Prober cannot tell: ErrNoProbe.
func CanDelete(ctx context.Context, d Deleter, r Resource) error {
	p, ok := d.(Prober)
	if !ok {
		return ErrNoProbe
	}
	return p.CanDelete(ctx, r)
}

// CanDelete calls the Prober of the Deleter registered for r.Type.
func (b ByType) CanDelete(ctx context.Context, r Resource) error {
	d, err := b.get(r)
	if err != nil {
		return err
	}
	return CanDelete(ctx, d, r)
}

// ErrNotFinishable is what Finishable wraps when a reap of the plan would not
// end with every step done.
var ErrNotFinishable = errors.New("footprint: the teardown would not finish")

// Finishable says whether a reap of plan, as report (a ModeReport Execute of
// the same plan, made just now) found it, would end with every step done:
// every step would delete, is gone, or is kept for good, and the caller may
// delete each step that would delete (CanDelete on d). nil means it would. A
// step that is refused (in use, changed since the plan, or refused by the
// Deleter), skipped, failed or not run is ErrNotFinishable; a delete the
// caller may not make wraps permission.ErrDenied; one it cannot check is
// ErrNoProbe or the probe's own error. Every error means "do not claim".
//
// It calls CanDelete once for each step that would delete, in plan order,
// and stops at the first error. A vouched answer (ErrNoProbeVouched) is
// ErrNoProbe to it: only FinishableVouched accepts one.
func Finishable(ctx context.Context, plan *Plan, report *Result, d Deleter) error {
	_, err := finishable(ctx, plan, report, d, nil)
	return err
}

// FinishableVouched is Finishable, except for a step whose CanDelete gives
// the vouched answer: ErrNoProbeVouched, alone or wrapped, but not joined
// with another error. That step counts as one the caller may delete when
// accept, called with the step's planned Resource, returns nil (libs#121).
// An accept that returns an error refuses it, and the error FinishableVouched
// returns wraps both that error and the vouched answer. A nil accept accepts
// nothing. Every other answer is judged as Finishable judges it: plain
// ErrNoProbe, a denial, and any other error still refuse.
//
// vouched is the index in plan.Steps of each step accepted on the vouched
// answer, in plan order: steps that a reap will delete with no probe to say
// the caller may. It is nil when err is not nil. The caller decides when it
// may rely on a Deleter's vouch (lastmile: only to resume its own stale
// teardown), and what accept checks before it does.
func FinishableVouched(ctx context.Context, plan *Plan, report *Result, d Deleter, accept func(Resource) error) (vouched []int, err error) {
	return finishable(ctx, plan, report, d, accept)
}

// finishable is Finishable, and with accept, FinishableVouched.
func finishable(ctx context.Context, plan *Plan, report *Result, d Deleter, accept func(Resource) error) ([]int, error) {
	switch {
	case plan == nil || report == nil:
		return nil, fmt.Errorf("%w: no plan, or no report of it", ErrNotFinishable)
	case report.Mode != ModeReport:
		return nil, fmt.Errorf("%w: the report was made in mode %q, not %q", ErrNotFinishable, report.Mode, ModeReport)
	case len(report.Actions) != len(plan.Steps):
		return nil, fmt.Errorf("%w: the report has %d steps, the plan %d", ErrNotFinishable, len(report.Actions), len(plan.Steps))
	case d == nil:
		return nil, fmt.Errorf("%w: no deleter", ErrNotFinishable)
	}
	var open []string
	for i, a := range report.Actions {
		switch a.Outcome {
		case OutcomeWouldDelete, OutcomeGone, OutcomeKept:
		default:
			why := a.Reason
			if a.Err != nil {
				why = a.Err.Error()
			}
			open = append(open, fmt.Sprintf("%s %s (%s: %s)", plan.Steps[i].Resource.Type, a.ARN, a.Outcome, why))
		}
	}
	if len(open) > 0 {
		return nil, fmt.Errorf("%w: %s", ErrNotFinishable, strings.Join(open, "; "))
	}
	var vouched []int
	for i, a := range report.Actions {
		if a.Outcome != OutcomeWouldDelete {
			continue
		}
		r := plan.Steps[i].Resource
		err := CanDelete(ctx, d, r)
		switch {
		case err == nil:
			continue
		case permission.Denied(err):
			return nil, fmt.Errorf("may not delete %s %s: %w", a.Type, a.ARN, err)
		case accept == nil || !vouchedOnly(err):
			return nil, fmt.Errorf("cannot tell whether it may delete %s %s: %w", a.Type, a.ARN, err)
		}
		if aerr := accept(r); aerr != nil {
			return nil, fmt.Errorf("cannot tell whether it may delete %s %s: %w; its vouch is not accepted: %w", a.Type, a.ARN, err, aerr)
		}
		vouched = append(vouched, i)
	}
	return vouched, nil
}

// vouchedOnly reports whether err is the vouched answer alone:
// ErrNoProbeVouched, or an error that wraps it through single wrappers
// (Unwrap() error) only. One that joins it with another answer (errors.Join,
// fmt.Errorf with two %w: Unwrap() []error) may carry a denial or a "cannot
// tell" beside it, so it is not.
func vouchedOnly(err error) bool {
	for err != nil {
		// Identity, link by link: errors.Is would also look inside a join.
		if err == ErrNoProbeVouched {
			return true
		}
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}
