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
type Prober interface {
	CanDelete(ctx context.Context, r Resource) error
}

// ErrNoProbe is CanDelete's answer for a Deleter that is not a Prober (or a
// ByType with no Prober for the type): it cannot tell.
var ErrNoProbe = errors.New("footprint: the deleter cannot check its permissions without deleting")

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
// and stops at the first error.
func Finishable(ctx context.Context, plan *Plan, report *Result, d Deleter) error {
	switch {
	case plan == nil || report == nil:
		return fmt.Errorf("%w: no plan, or no report of it", ErrNotFinishable)
	case report.Mode != ModeReport:
		return fmt.Errorf("%w: the report was made in mode %q, not %q", ErrNotFinishable, report.Mode, ModeReport)
	case len(report.Actions) != len(plan.Steps):
		return fmt.Errorf("%w: the report has %d steps, the plan %d", ErrNotFinishable, len(report.Actions), len(plan.Steps))
	case d == nil:
		return fmt.Errorf("%w: no deleter", ErrNotFinishable)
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
		return fmt.Errorf("%w: %s", ErrNotFinishable, strings.Join(open, "; "))
	}
	for i, a := range report.Actions {
		if a.Outcome != OutcomeWouldDelete {
			continue
		}
		if err := CanDelete(ctx, d, plan.Steps[i].Resource); err != nil {
			if permission.Denied(err) {
				return fmt.Errorf("may not delete %s %s: %w", a.Type, a.ARN, err)
			}
			return fmt.Errorf("cannot tell whether it may delete %s %s: %w", a.Type, a.ARN, err)
		}
	}
	return nil
}
