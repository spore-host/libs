package lastmile

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/spore-host/libs/footprint"
	"github.com/spore-host/libs/lifecycle"
	"github.com/spore-host/libs/permission"
)

// Reap mode (libs#79). See the package doc, "Reap mode", for the rules; this
// file is their code.

// Lease-end and budget bounds.
const (
	// maxLeaseReserve caps the part of the budget kept back for the lease's
	// end (Finish, Suspend, Release) and a table's close.
	maxLeaseReserve = 5 * time.Second
	// leaseEndAttempts is how many times the lease's end is tried.
	leaseEndAttempts = 3
	// leaseEndPause is the pause between those tries.
	leaseEndPause = 200 * time.Millisecond
)

// reserve is the part of the budget kept back for the lease's end: a quarter,
// at most maxLeaseReserve.
func (r *runner) reserve() time.Duration { return min(r.o.Budget/4, maxLeaseReserve) }

// roomToClaim says why too little of the budget is left to claim a lease,
// delete and give it back (two reserves), or "" when there is room.
func (r *runner) roomToClaim() string {
	if left := time.Until(r.deadline); left < 2*r.reserve() {
		return fmt.Sprintf("only %s of the budget left, under the %s a claim needs", left.Round(time.Millisecond), 2*r.reserve())
	}
	return ""
}

// finishable is the finish check: it says why the caller cannot carry a
// teardown of claimScope through plan (made just now, with report its
// report-mode run) to the end, or "" when it can. Each check changes
// nothing, and anything it cannot tell is a reason not to claim:
//
//   - room in the budget for the claim, the deletes and the lease's end;
//   - a footprint that loaded in full (a plan from a partial one would
//     finish the lease over what it missed);
//   - every step of the plan would delete, is gone, or is kept for good,
//     and the Deleter (a footprint.Prober) says the caller may delete each
//     one that would delete (footprint.Finishable);
//   - the caller may make every lifecycle write the teardown makes on
//     claimScope's item (lifecycle.Client.ProbeTeardown).
func (r *runner) finishable(ctx context.Context, claimScope string, p *footprint.Plan, report *footprint.Result, needFootprint bool) string {
	if why := r.roomToClaim(); why != "" {
		return why
	}
	if needFootprint && r.footprintErr != "" {
		return r.footprintErr
	}
	if p != nil && len(p.Steps) > 0 {
		d, _ := r.deleter()
		if _, err := call1(ctx, func() (struct{}, error) { return struct{}{}, footprint.Finishable(ctx, p, report, d) }); err != nil {
			return err.Error()
		}
	}
	if _, err := call1(ctx, func() (struct{}, error) {
		return struct{}{}, r.o.Lifecycle.ProbeTeardown(ctx, r.o.Tool, claimScope)
	}); err != nil {
		if permission.Denied(err) {
			return "may not write the lease: " + err.Error()
		}
		return "cannot tell whether it may write the lease: " + err.Error()
	}
	return ""
}

// notTaken records a would-action reap mode judged due but did not take,
// with why, and the plan it would have run.
func (r *runner) notTaken(a Action, sc string, p *footprint.Plan, report *footprint.Result, why string) {
	if a.Kind != "" {
		a.Detail = joinDetail(a.Detail, "not taken: "+why)
		r.would(a)
	}
	if p != nil && report != nil {
		r.reportRows(sc, p, report, "not taken: "+why)
	}
	r.note("%s: not claimed: %s", sc, why)
}

func joinDetail(a, b string) string {
	if a == "" {
		return b
	}
	return a + "; " + b
}

// resumeReap resumes a teardown whose holder died, once the finish check
// passes: it takes the stale lease over as judged (ClaimIfUnchanged with
// the item as read; the grace again only for an IDLE item, since a TEARDOWN
// one was claimed after its grace) and runs the plan. A caller with
// FullVisibility reads the activity signals again under the lease first.
func (r *runner) resumeReap(ctx context.Context, sc string, it lifecycle.Item, a Action) {
	o := &r.o
	p, report := r.planned(ctx, sc, r.scopeResources(ctx, sc))
	if why := r.finishable(ctx, sc, p, report, true); why != "" {
		r.notTaken(a, sc, p, report, why)
		return
	}
	grace := time.Duration(0)
	if it.State == lifecycle.StateIdle {
		grace = o.Grace
	}
	lease, err := call1(ctx, func() (*lifecycle.Lease, error) {
		return o.Lifecycle.ClaimIfUnchanged(ctx, o.Tool, sc, grace, lifecycle.ExpectOf(it, true))
	})
	if !r.claimed(sc, lease, err) {
		return
	}
	r.did(a)
	if o.FullVisibility && !r.stillIdle(ctx, sc, lease) {
		return
	}
	r.reapPlan(ctx, sc, p, lease)
}

// idleReap is reap mode's idle check of a tool with no backstop, once its
// activity signals read idle and nothing keeps its item in use: an idle
// Observe (which starts the grace if nothing has), then, once the item has
// been idle for the grace and the finish check passes, ClaimIfUnchanged with
// the grace on the item as Observe left it, the activity signals read again
// under the lease, and the plan.
func (r *runner) idleReap(ctx context.Context, sc string) {
	o := &r.o
	key := lifecycle.ItemKey(o.Tool, sc)
	obs, err := call1(ctx, func() (lifecycle.Observation, error) { return o.Lifecycle.ObserveDetail(ctx, o.Tool, sc, false) })
	if err != nil {
		r.warn("%s: observe idle: %v", key, err)
		return
	}
	it := obs.Item
	switch {
	case o.Lifecycle.InUse(it, 0):
		// A creator's live mark (the idle Observe records nothing over
		// one), or a lease taken since.
		r.note("%s: in use as observed; nothing to tear down", key)
		return
	case it.State != lifecycle.StateIdle || it.IdleSince.IsZero():
		r.note("%s: observed %s; nothing to tear down", key, it.State)
		return
	}
	idleFor := max(r.now().Sub(it.IdleSince), 0)
	if idleFor < o.Grace {
		started := ""
		if obs.MadeItem || idleFor < time.Minute {
			started = " (Observe started it now)"
		}
		r.note("%s: idle for %s of the %s grace%s", key, idleFor.Round(time.Minute), o.Grace, started)
		return
	}
	a := Action{
		Kind:   KindIdleTeardown,
		Scope:  sc,
		Region: sc,
		Target: key,
		Detail: fmt.Sprintf("idle since %s, %s; grace %s", it.IdleSince.Format(time.RFC3339), idleFor.Round(time.Minute), o.Grace),
	}
	p, report := r.planned(ctx, sc, r.scopeResources(ctx, sc))
	if why := r.finishable(ctx, sc, p, report, true); why != "" {
		r.notTaken(a, sc, p, report, why)
		return
	}
	lease, err := call1(ctx, func() (*lifecycle.Lease, error) {
		return o.Lifecycle.ClaimIfUnchanged(ctx, o.Tool, sc, o.Grace, lifecycle.ExpectOf(it, true))
	})
	if !r.claimed(sc, lease, err) {
		return
	}
	r.did(a)
	if !r.stillIdle(ctx, sc, lease) {
		return
	}
	r.reapPlan(ctx, sc, p, lease)
}

// observeActive records what reap mode's idle check saw, active, as the
// backstop it stands in for does every tick: the item ACTIVE, its grace
// stopped. A failure is a warning; nothing waits on it.
func (r *runner) observeActive(ctx context.Context, sc string) {
	o := &r.o
	if _, err := call1(ctx, func() (lifecycle.Observation, error) { return o.Lifecycle.ObserveDetail(ctx, o.Tool, sc, true) }); err != nil {
		r.warn("%s: observe active: %v", lifecycle.ItemKey(o.Tool, sc), err)
	}
}

// claimed reports whether a claim succeeded, with a note or a warning if
// not. A refusal (a creator, a backstop or another last mile got there
// first) is a note.
func (r *runner) claimed(sc string, lease *lifecycle.Lease, err error) bool {
	key := lifecycle.ItemKey(r.o.Tool, sc)
	switch {
	case errors.Is(err, lifecycle.ErrNotClaimable):
		r.note("%s: not claimed: %v", key, err)
		return false
	case err != nil:
		r.warn("%s: claim: %v", key, err)
		return false
	case lease == nil:
		r.warn("%s: claim: no lease", key)
		return false
	}
	return true
}

// stillIdle reads the activity signals again under the lease, and gives the
// lease back (Release: activity was found) if any is live or cannot be read.
func (r *runner) stillIdle(ctx context.Context, sc string, lease *lifecycle.Lease) bool {
	o := &r.o
	key := lifecycle.ItemKey(o.Tool, sc)
	if o.Activity == nil {
		r.endLease(sc, lease.Release, "released: FullVisibility is set but Activity is nil")
		return false
	}
	active, err := call1(ctx, func() (bool, error) { return o.Activity(ctx, sc) })
	switch {
	case err != nil:
		r.warn("%s: activity read under the lease failed, counted as active: %v", key, err)
	case active:
		r.note("%s: active again under the lease", key)
	default:
		return true
	}
	r.endLease(sc, lease.Release, "released: activity under the lease")
	return false
}

// reapPlan runs p in reap mode under lease, in the budget less the reserve,
// and ends the lease: Finish when every step is deleted, gone or kept;
// Release when nothing was deleted and a step was refused (something is in
// use: activity, which restarts the grace); Suspend otherwise (IDLE,
// incomplete, its grace kept, no lease left for a creator to wait on). A
// lease lost along the way (a creator or another caller took it over) is
// left to its new holder.
func (r *runner) reapPlan(ctx context.Context, sc string, p *footprint.Plan, lease *lifecycle.Lease) {
	var res *footprint.Result
	var err error
	if p != nil && len(p.Steps) > 0 {
		d, _ := r.deleter()
		wctx, cancel := context.WithDeadline(ctx, r.deadline.Add(-r.reserve()))
		res, err = call1(wctx, func() (*footprint.Result, error) { return footprint.Execute(wctx, p, footprint.ModeReap, d, lease) })
		cancel()
		if res != nil {
			r.reapRows(sc, p, res)
		}
	}
	deleted := count(res, footprint.OutcomeDeleted)
	switch {
	case errors.Is(err, lifecycle.ErrLeaseLost):
		r.note("%s: the lease was taken over (%v); stopped, and left to its new holder", sc, err)
	case complete(p, res) && err == nil:
		r.endLease(sc, lease.Finish, "finished: the teardown is complete")
	case deleted == 0 && count(res, footprint.OutcomeRefused) > 0:
		r.endLease(sc, lease.Release, "released: something is in use, and nothing was deleted")
	default:
		why := "a step did not complete"
		if err != nil {
			why += ": " + err.Error()
		}
		r.endLease(sc, lease.Suspend, "suspended: "+why+"; the backstop, or a later run, resumes it")
	}
}

// reapRows records a reap-mode run: a did-delete for each step deleted, a
// warning for each that failed or stopped, and a note for the rest.
func (r *runner) reapRows(sc string, p *footprint.Plan, out *footprint.Result) {
	for i, a := range out.Actions {
		res := p.Steps[i].Resource
		switch a.Outcome {
		case footprint.OutcomeDeleted:
			r.did(Action{Kind: KindDelete, Scope: sc, Region: res.Region, Target: a.ARN, Type: a.Type, Name: a.Name})
		case footprint.OutcomeFailed, footprint.OutcomeStopped:
			r.warn("%s: %s: %s: %v", sc, a.ARN, a.Reason, a.Err)
		default:
			r.note("%s: %s: %s (%s)", sc, a.ARN, a.Outcome, a.Reason)
		}
	}
}

// complete reports whether res ends p with every step deleted, gone or kept
// (an empty plan is complete).
func complete(p *footprint.Plan, res *footprint.Result) bool {
	if p == nil || len(p.Steps) == 0 {
		return true
	}
	if res == nil || len(res.Actions) != len(p.Steps) {
		return false
	}
	for _, a := range res.Actions {
		switch a.Outcome {
		case footprint.OutcomeDeleted, footprint.OutcomeGone, footprint.OutcomeKept:
		default:
			return false
		}
	}
	return true
}

func count(res *footprint.Result, o footprint.Outcome) int {
	if res == nil {
		return 0
	}
	return res.Count(o)
}

// endLease ends the lease with end (Finish, Suspend or Release), on Run's
// own context uncancelled, for at most the reserve: a run its budget or its
// caller cut off still gives the lease back. It is tried leaseEndAttempts
// times. A lease lost meanwhile is its new holder's. One it cannot end stays
// live until it goes stale, which it warns about. After a Finish the scope's
// table is checked again: it may now be empty.
func (r *runner) endLease(sc string, end func(context.Context) error, what string) {
	key := lifecycle.ItemKey(r.o.Tool, sc)
	ectx, cancel := context.WithTimeout(context.WithoutCancel(r.parent), r.reserve())
	defer cancel()
	var err error
	for attempt := 1; attempt <= leaseEndAttempts; attempt++ {
		_, err = call1(ectx, func() (struct{}, error) { return struct{}{}, end(ectx) })
		if err == nil || errors.Is(err, lifecycle.ErrLeaseLost) || ectx.Err() != nil {
			break
		}
		t := time.NewTimer(leaseEndPause)
		select {
		case <-ectx.Done():
		case <-t.C:
		}
		t.Stop()
	}
	switch {
	case err == nil:
		r.note("%s: lease %s", key, what)
		if region, rerr := r.o.Lifecycle.RegionFor(sc); rerr == nil {
			delete(r.tablesChecked, region)
		}
	case errors.Is(err, lifecycle.ErrLeaseLost):
		r.note("%s: the lease was taken over before it could be %s", key, firstWord(what))
	default:
		r.warn("%s: the lease could not be %s (%v): it stays held until it goes stale (%s)", key, firstWord(what), err, lifecycle.DefaultStaleAfter)
	}
}

func firstWord(s string) string {
	for i, c := range s {
		if c == ':' || c == ' ' {
			return s[:i]
		}
	}
	return s
}

// residueReap removes the residue, once no lifecycle item of the tool is left
// in any scope (the caller judged that) and the finish check passes. It
// works under the global lease, so a creator that marks the global scope
// waits for it: the global item, absent as judged, is recorded IDLE
// (SetIdleIfUnchanged with the absent item, so a creator that made it since
// wins) and claimed at once (ClaimIfUnchanged, no grace: the residue's
// judgment is that no item is left anywhere). Under the lease every scope's
// item is read again; any one back means the residue is needed again. In
// every case the global item it made is finished, restoring the absence it
// judged, and a residue delete that did not complete is tried again by the
// next run.
func (r *runner) residueReap(ctx context.Context, all []string) {
	o := &r.o
	sc := lifecycle.ScopeGlobal
	p, report := r.planned(ctx, sc, o.Residue)
	if p == nil || report == nil {
		return
	}
	if report.Count(footprint.OutcomeWouldDelete) == 0 {
		r.reportRows(sc, p, report, "")
		return
	}
	if why := r.finishable(ctx, sc, p, report, false); why != "" {
		r.notTaken(Action{}, sc, p, report, why)
		return
	}
	key := lifecycle.ItemKey(o.Tool, sc)
	it, err := call1(ctx, func() (lifecycle.Item, error) {
		return o.Lifecycle.SetIdleIfUnchanged(ctx, o.Tool, sc, lifecycle.Expect{})
	})
	if errors.Is(err, lifecycle.ErrChanged) || errors.Is(err, lifecycle.ErrInUse) {
		r.note("residue kept: %s appeared while it was judged", key)
		return
	}
	if err != nil {
		r.warn("residue: record %s idle to take its lease: %v", key, err)
		return
	}
	var lease *lifecycle.Lease
	for attempt := 1; attempt <= leaseEndAttempts; attempt++ {
		lease, err = call1(ctx, func() (*lifecycle.Lease, error) {
			return o.Lifecycle.ClaimIfUnchanged(ctx, o.Tool, sc, 0, lifecycle.ExpectOf(it, true))
		})
		if err == nil || errors.Is(err, lifecycle.ErrNotClaimable) || ctx.Err() != nil {
			break
		}
	}
	if !r.claimed(sc, lease, err) {
		if !errors.Is(err, lifecycle.ErrNotClaimable) {
			r.warn("residue: %s is left IDLE with no lease, as recorded to fence the residue", key)
		}
		return
	}
	if !r.noResidueItems(ctx, regionsOf(all), "residue needed again") {
		r.endLease(sc, lease.Finish, "finished: the residue is needed again; the global item made to fence it is removed")
		return
	}
	var res *footprint.Result
	d, _ := r.deleter()
	wctx, cancel := context.WithDeadline(ctx, r.deadline.Add(-r.reserve()))
	res, err = call1(wctx, func() (*footprint.Result, error) { return footprint.Execute(wctx, p, footprint.ModeReap, d, lease) })
	cancel()
	if res != nil {
		r.reapRows(sc, p, res)
	}
	switch {
	case errors.Is(err, lifecycle.ErrLeaseLost):
		r.note("%s: the lease was taken over (%v); stopped, and left to its new holder", sc, err)
	case complete(p, res) && err == nil:
		r.endLease(sc, lease.Finish, "finished: the residue is removed")
	default:
		r.endLease(sc, lease.Finish, "finished: the residue is not all removed; the next run tries again")
	}
}

// regionsOf is all without the global scope.
func regionsOf(all []string) []string {
	var out []string
	for _, sc := range all {
		if sc != lifecycle.ScopeGlobal {
			out = append(out, sc)
		}
	}
	return out
}

// closeTable closes an empty lifecycle table (CloseTableIfEmpty, which
// re-checks under its sentinel that no tool's item is left), once there is
// room in the budget and the caller may make its writes
// (lifecycle.Client.ProbeClose). The table is the suite's (ToolShared): no
// tool's footprint teardown removes it, and CloseTableIfEmpty is the only
// way it goes.
func (r *runner) closeTable(ctx context.Context, a Action) {
	if why := r.roomToClaim(); why != "" {
		a.Detail = joinDetail(a.Detail, "not taken: "+why)
		r.would(a)
		return
	}
	if _, err := call1(ctx, func() (struct{}, error) { return struct{}{}, r.o.Lifecycle.ProbeClose(ctx, a.Region) }); err != nil {
		why := "cannot tell whether it may close it: " + err.Error()
		if permission.Denied(err) {
			why = "may not close it: " + err.Error()
		}
		a.Detail = joinDetail(a.Detail, "not taken: "+why)
		r.would(a)
		return
	}
	gone, err := call1(ctx, func() (bool, error) { return r.o.Lifecycle.CloseTableIfEmpty(ctx, a.Region) })
	switch {
	case err != nil:
		r.warn("close %s in %s: %v", lifecycle.TableName, a.Region, err)
	case gone:
		r.did(a)
	default:
		r.note("%s in %s not closed: another caller is closing it, or an item appeared", lifecycle.TableName, a.Region)
	}
}
