package lastmile

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/aws/smithy-go"

	"github.com/spore-host/libs/footprint"
	"github.com/spore-host/libs/lifecycle"
	"github.com/spore-host/libs/permission"
)

// Reap mode (libs#79). See the package doc, "Reap mode", for the rules; this
// file is their code.

// Lease-end and budget bounds.
const (
	// maxLeaseReserve caps the reserve: the part of the budget kept back for
	// each of the claim, the deletes and the lease's end (Finish, Suspend,
	// Release) or a table's close.
	maxLeaseReserve = 5 * time.Second
	// claimReserves is how many reserves must be left to claim: one for the
	// claim (and for giving back one whose answer is lost), one for the
	// deletes, one for the lease's end.
	claimReserves = 3
	// leaseEndAttempts is how many times the lease's end, the claim, and the
	// read that finds a lease whose claim's answer was lost are each tried.
	leaseEndAttempts = 3
	// leaseEndPause is the pause between those tries.
	leaseEndPause = 200 * time.Millisecond
)

// reserve is the part of the budget kept back for each of the claim, the
// deletes and the lease's end: a quarter, at most maxLeaseReserve.
func (r *runner) reserve() time.Duration { return min(r.o.Budget/4, maxLeaseReserve) }

// roomToClaim says why too little of the budget is left to claim a lease,
// delete under it and give it back (claimReserves reserves), or "" when
// there is room.
func (r *runner) roomToClaim() string {
	if left := time.Until(r.deadline); left < claimReserves*r.reserve() {
		return fmt.Sprintf("only %s of the budget left, under the %s a claim needs", left.Round(time.Millisecond), claimReserves*r.reserve())
	}
	return ""
}

// underLease is the context of the work under a lease (the deletes, the
// reads made again under it): ctx, ending a reserve before the budget does,
// so that the lease's end always has its reserve.
func (r *runner) underLease(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithDeadline(ctx, r.deadline.Add(-r.reserve()))
}

// leaseEndContext is the context of a lease's end: Run's own, uncancelled,
// for at most the reserve, so that a run its budget or its caller cut off
// still ends the lease.
func (r *runner) leaseEndContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(r.parent), r.reserve())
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
//     one that would delete (footprint.Finishable), or, with accept (only a
//     resume of the tool's own stale TEARDOWN lease: vouchFor), vouches for
//     a delete it cannot probe that accept accepts
//     (footprint.FinishableVouched, libs#121);
//   - the caller may make every lifecycle write the teardown makes on
//     claimScope's item (lifecycle.Client.ProbeTeardown);
//   - and, once more, after the probes, room in the budget (the claim
//     checks it a last time).
//
// vouched is the index in p.Steps of each step accepted on the Deleter's
// vouch, when the check passes.
func (r *runner) finishable(ctx context.Context, claimScope string, p *footprint.Plan, report *footprint.Result, needFootprint bool,
	accept func(footprint.Resource) error) (why string, vouched []int) {
	if why := r.roomToClaim(); why != "" {
		return why, nil
	}
	if needFootprint && r.footprintErr != "" {
		return r.footprintErr, nil
	}
	if p != nil && len(p.Steps) > 0 {
		d, _ := r.deleter()
		var err error
		vouched, err = call1(ctx, func() ([]int, error) {
			if accept == nil {
				return nil, footprint.Finishable(ctx, p, report, d)
			}
			return footprint.FinishableVouched(ctx, p, report, d, accept)
		})
		if err != nil {
			return err.Error(), nil
		}
	}
	if _, err := call1(ctx, func() (struct{}, error) {
		return struct{}{}, r.o.Lifecycle.ProbeTeardown(ctx, r.o.Tool, claimScope)
	}); err != nil {
		if permission.Denied(err) {
			return "may not write the lease: " + err.Error(), nil
		}
		return "cannot tell whether it may write the lease: " + err.Error(), nil
	}
	if why := r.roomToClaim(); why != "" {
		return why, nil
	}
	return "", vouched
}

// ownStaleTeardown reports whether it, which the caller found under a stale
// lease, is the tool's own teardown whose holder died: the tool's item,
// TEARDOWN (claimed after its grace, and never given back), under a teardown
// claim, not a lock. Only resuming it may rely on a Deleter's vouch for a
// delete it cannot probe (libs#121); an IDLE item under a stale lease, and
// every claim that starts a teardown (the idle teardown, the residue's
// fence), may not.
func (r *runner) ownStaleTeardown(it lifecycle.Item) bool {
	return it.Tool == r.o.Tool && it.State == lifecycle.StateTeardown && it.Lease != nil && it.Lease.Kind == ""
}

// vouchFor is the accept of footprint.FinishableVouched for a resume of the
// tool's own stale teardown, over p (libs#121): a step whose delete the
// Deleter cannot probe but vouches for is accepted only if it passes
// footprint.Deletable both as planned (the footprint's row, with its tags)
// and as read live (the Describe of the report-mode run the plan was judged
// by, in seen, overlaid as Execute's re-check overlays it: footprint.Live).
// A step with no live read is refused.
func vouchFor(p *footprint.Plan, seen *described) func(footprint.Resource) error {
	return func(planned footprint.Resource) error {
		if ok, why := footprint.Deletable(planned, p.Tool, p.Patterns); !ok {
			return errors.New("its planned row fails the guard: " + why)
		}
		fresh, ok := seen.get(planned.ARN)
		if !ok {
			return errors.New("it was not read live")
		}
		if ok, why := footprint.Deletable(footprint.Live(planned, fresh), p.Tool, p.Patterns); !ok {
			return errors.New("its live tags fail the guard: " + why)
		}
		return nil
	}
}

// described records what a Deleter's Describe returned, by ARN: the live
// state a report-mode plan was judged by (plannedLive). It is safe for
// concurrent use: call1 may return before the Execute it runs is over.
type described struct {
	mu   sync.Mutex
	seen map[string]footprint.Resource
}

func (s *described) put(arn string, r footprint.Resource) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.seen == nil {
		s.seen = map[string]footprint.Resource{}
	}
	s.seen[arn] = r
}

func (s *described) get(arn string) (footprint.Resource, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.seen[arn]
	return r, ok
}

// recording is a Deleter that records each Describe that d answers without
// an error in seen. Only report mode's Execute plans with it, which calls
// Describe alone; its Delete is d's.
type recording struct {
	footprint.Deleter
	seen *described
}

func (d recording) Describe(ctx context.Context, r footprint.Resource) (footprint.Resource, error) {
	fresh, err := d.Deleter.Describe(ctx, r)
	if err == nil {
		d.seen.put(r.ARN, fresh)
	}
	return fresh, err
}

// noteVouched notes each step of p accepted on the Deleter's vouch (vouched,
// from finishable), so that a reader of the log sees each delete a reap
// makes with no probe to say the caller may (libs#121).
func (r *runner) noteVouched(sc string, p *footprint.Plan, vouched []int) {
	for _, i := range vouched {
		res := p.Steps[i].Resource
		r.note("%s: %s %s: accepted with no probe: %s; it passes footprint.Deletable as planned and as read live, and this resumes %s's own stale teardown",
			sc, res.Type, res.ARN, vouchedWhy, r.o.Tool)
	}
}

// What the log says of a step accepted, or one a reap would accept, on the
// Deleter's vouch (libs#121).
const (
	// vouchedWhy: why reap mode accepted it.
	vouchedWhy = "its delete cannot be probed, and the Deleter vouches that it never reports a refusal as not found (footprint.ErrNoProbeVouched)"
	// vouchedIf: when report mode says a reap would.
	vouchedIf = "the Deleter vouches that it never reports a refusal as not found (footprint.ErrNoProbeVouched): it passes footprint.Deletable as planned and as read live"
)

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
// FullVisibility reads the activity signals before the claim (in use, or
// cannot tell: not claimed, nothing written) and again under the lease.
//
// Only here, and only for the tool's own TEARDOWN item (ownStaleTeardown),
// does the finish check accept a delete the Deleter cannot probe but vouches
// for, on a row that passes the guard as planned and as read live (vouchFor,
// libs#121). Each such row is noted before the claim, and its delete, if
// made, says so.
func (r *runner) resumeReap(ctx context.Context, sc string, it lifecycle.Item, a Action) {
	o := &r.o
	p, report, seen := r.plannedLive(ctx, sc, r.scopeResources(ctx, sc))
	if o.FullVisibility {
		if why := r.activityBlocks(ctx, sc); why != "" {
			r.notTaken(a, sc, p, report, why)
			return
		}
	}
	var accept func(footprint.Resource) error
	if r.ownStaleTeardown(it) {
		accept = vouchFor(p, seen)
	}
	why, vouched := r.finishable(ctx, sc, p, report, true, accept)
	if why != "" {
		r.notTaken(a, sc, p, report, why)
		return
	}
	r.noteVouched(sc, p, vouched)
	grace := time.Duration(0)
	if it.State == lifecycle.StateIdle {
		grace = o.Grace
	}
	lease, _ := r.claim(ctx, sc, grace, lifecycle.ExpectOf(it, true), bySuspend)
	if lease == nil {
		return
	}
	r.did(a)
	if o.FullVisibility && !r.stillIdle(ctx, sc, lease) {
		return
	}
	r.reapPlan(ctx, sc, p, lease, vouched)
}

// activityBlocks reads the activity signals of a tool with FullVisibility
// before a resume claims, and says why not to claim (in use, or cannot
// tell), or "" when they read idle. It writes nothing: a resume that finds
// activity leaves the item as it is for the backstop, or a later run.
func (r *runner) activityBlocks(ctx context.Context, sc string) string {
	o := &r.o
	if o.Activity == nil {
		return "FullVisibility is set but Activity is nil"
	}
	active, err := call1(ctx, func() (bool, error) { return o.Activity(ctx, sc) })
	switch {
	case err != nil:
		return "cannot tell whether it is in use: activity read failed: " + err.Error()
	case active:
		return "in use: its activity signals read live"
	}
	return ""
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
	// A fresh claim: a delete it cannot probe claims nothing, vouched or
	// not (libs#121).
	if why, _ := r.finishable(ctx, sc, p, report, true, nil); why != "" {
		r.notTaken(a, sc, p, report, why)
		return
	}
	lease, _ := r.claim(ctx, sc, o.Grace, lifecycle.ExpectOf(it, true), bySuspend)
	if lease == nil {
		return
	}
	r.did(a)
	if !r.stillIdle(ctx, sc, lease) {
		return
	}
	r.reapPlan(ctx, sc, p, lease, nil)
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

// giveBack is how a lease the run cannot go on with is ended: Suspend for a
// resume or an idle teardown (IDLE, incomplete, the grace kept), Finish for
// the residue's fence (the global item it made, so that the absence it
// judged is restored).
type giveBack struct {
	what string
	end  func(*lifecycle.Lease, context.Context) error
}

var (
	bySuspend = giveBack{"suspended", (*lifecycle.Lease).Suspend}
	byFinish  = giveBack{"finished", (*lifecycle.Lease).Finish}
)

// claimAnswer is one ClaimIfUnchanged's answer.
type claimAnswer struct {
	lease *lifecycle.Lease
	err   error
}

// claim takes sc's lease (ClaimIfUnchanged with grace on the item as e), once
// there is still room for it, and returns it, or nil with a note or a
// warning. A throttle (answered without applying) is tried again, a
// leaseEndPause apart, while the claim's share of the budget lasts.
//
// The claim runs on a context that ends two reserves before the budget does;
// an answer that has not come by then is waited for one reserve more. A claim
// that did not answer with its lease in time may have applied all the same:
// an error after the write went through (a dropped connection), a refusal of
// its own write that an SDK retry of an applied one met (Sent), an answer
// after its share of the budget, or none. Unless it was refused on the item
// as read (nothing sent), its lease is given back: the one it answered with,
// or this Client's own found on the item (lifecycle.AdoptLease), ended with
// back on Run's own context, uncancelled. settled is false only when that
// could not be told or done: a lease may then be left until it goes stale,
// which is warned of.
func (r *runner) claim(ctx context.Context, sc string, grace time.Duration, e lifecycle.Expect, back giveBack) (lease *lifecycle.Lease, settled bool) {
	o := &r.o
	key := lifecycle.ItemKey(o.Tool, sc)
	if why := r.roomToClaim(); why != "" {
		r.note("%s: not claimed: %s", key, why)
		return nil, true
	}
	cctx, cancel := context.WithDeadline(ctx, r.deadline.Add(-2*r.reserve()))
	defer cancel()
	var got claimAnswer
	answered := false
	for attempt := 1; attempt <= leaseEndAttempts; attempt++ {
		got, answered = r.claimOnce(cctx, sc, grace, e)
		if !answered || !throttle(got.err) || attempt == leaseEndAttempts || !pause(cctx, leaseEndPause) {
			break
		}
	}
	late := cctx.Err() != nil
	var nc *lifecycle.NotClaimableError
	switch {
	case answered && got.err == nil && got.lease != nil && !late:
		return got.lease, true
	case answered && got.err == nil && got.lease != nil:
		r.warn("%s: the claim answered after its share of the budget; its lease is given back", key)
		return nil, r.endLease(sc, func(c context.Context) error { return back.end(got.lease, c) }, back.what+": the claim answered too late to go on")
	case answered && got.err == nil:
		r.warn("%s: claim: no lease", key)
	case answered && errors.As(got.err, &nc) && !nc.Sent:
		// Refused on the item as read: nothing was sent.
		r.note("%s: not claimed: %v", key, got.err)
		return nil, true
	case answered && errors.Is(got.err, lifecycle.ErrNotClaimable):
		r.note("%s: not claimed: %v", key, got.err)
	case answered:
		r.warn("%s: claim: %v", key, got.err)
	default:
		r.warn("%s: claim: no answer within its share of the budget", key)
	}
	return nil, r.giveBackOwn(sc, back, !answered)
}

// claimOnce sends one claim on cctx and waits for its answer, and once cctx
// is done, for at most one reserve more: answered is false when none came.
func (r *runner) claimOnce(cctx context.Context, sc string, grace time.Duration, e lifecycle.Expect) (claimAnswer, bool) {
	o := &r.o
	ch := make(chan claimAnswer, 1)
	go func() {
		var a claimAnswer
		defer func() {
			if p := recover(); p != nil {
				a = claimAnswer{err: fmt.Errorf("panic: %v", p)}
			}
			ch <- a
		}()
		a.lease, a.err = o.Lifecycle.ClaimIfUnchanged(cctx, o.Tool, sc, grace, e)
	}()
	select {
	case a := <-ch:
		return a, true
	case <-cctx.Done():
	}
	t := time.NewTimer(r.reserve())
	defer t.Stop()
	select {
	case a := <-ch:
		return a, true
	case <-t.C:
		return claimAnswer{}, false
	}
}

// giveBackOwn looks for this Client's own live lease on sc, which a claim
// that did not answer with it may have taken all the same, and ends it with
// back, the read and the end on one leaseEndContext. It reports whether no
// lease of the claim's is left: none was found (and the claim answered, so
// it cannot apply later), or it was ended.
func (r *runner) giveBackOwn(sc string, back giveBack, pending bool) bool {
	key := lifecycle.ItemKey(r.o.Tool, sc)
	ectx, cancel := r.leaseEndContext()
	defer cancel()
	l, err := tryLease(ectx, func(c context.Context) (*lifecycle.Lease, error) {
		return r.o.Lifecycle.AdoptLease(c, r.o.Tool, sc)
	})
	switch {
	case errors.Is(err, lifecycle.ErrLeaseLost) && pending:
		r.warn("%s: the claim has not applied yet; if it does once the run is over, its lease stays held until it goes stale (%s)", key, lifecycle.DefaultStaleAfter)
		return false
	case errors.Is(err, lifecycle.ErrLeaseLost):
		return true
	case err != nil:
		r.warn("%s: cannot tell whether the claim applied (%v): if it did, its lease stays held until it goes stale (%s)", key, err, lifecycle.DefaultStaleAfter)
		return false
	}
	r.note("%s: the claim applied though its answer was lost; its lease is given back", key)
	return r.endLeaseOn(ectx, sc, func(c context.Context) error { return back.end(l, c) }, back.what+": the claim's answer was lost")
}

// throttle reports whether err is a throttle, which DynamoDB answers without
// applying the request.
func throttle(err error) bool {
	var ae smithy.APIError
	if !errors.As(err, &ae) {
		return false
	}
	switch ae.ErrorCode() {
	case "ThrottlingException", "ProvisionedThroughputExceededException", "RequestLimitExceeded", "Throttling":
		return true
	}
	return false
}

// pause waits d, and reports false if ctx ended first.
func pause(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// stillIdle reads the activity signals again under the lease (on underLease,
// so the lease's end keeps its reserve), and gives the lease back if any is
// live (Release: activity was found, which restarts the grace) or cannot be
// read (Suspend: cannot tell is not activity; the grace is kept).
func (r *runner) stillIdle(ctx context.Context, sc string, lease *lifecycle.Lease) bool {
	o := &r.o
	key := lifecycle.ItemKey(o.Tool, sc)
	// Activity is not nil: both callers checked it before the claim (and a
	// nil one would be a panic, which call1 makes an error: cannot tell).
	lctx, cancel := r.underLease(ctx)
	defer cancel()
	active, err := call1(lctx, func() (bool, error) { return o.Activity(lctx, sc) })
	switch {
	case err != nil:
		r.warn("%s: activity read under the lease failed: cannot tell: %v", key, err)
		r.endLease(sc, lease.Suspend, "suspended: the activity could not be read under the lease")
	case active:
		r.note("%s: active again under the lease", key)
		r.endLease(sc, lease.Release, "released: activity under the lease")
	default:
		return true
	}
	return false
}

// reapPlan runs p in reap mode under lease, in the budget less the reserve,
// and ends the lease: Finish when every step is deleted, gone or kept;
// Release when nothing was deleted and a step was refused (something is in
// use: activity, which restarts the grace); Suspend otherwise (IDLE,
// incomplete, its grace kept, no lease left for a creator to wait on). A
// lease lost along the way (a creator or another caller took it over) is
// left to its new holder. vouched are the steps the finish check accepted on
// the Deleter's vouch (libs#121), whose deletes say so.
func (r *runner) reapPlan(ctx context.Context, sc string, p *footprint.Plan, lease *lifecycle.Lease, vouched []int) {
	var res *footprint.Result
	var err error
	if p != nil && len(p.Steps) > 0 {
		d, _ := r.deleter()
		wctx, cancel := r.underLease(ctx)
		res, err = call1(wctx, func() (*footprint.Result, error) { return footprint.Execute(wctx, p, footprint.ModeReap, d, lease) })
		cancel()
		if res != nil {
			r.reapRows(sc, p, res, vouched)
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
// warning for each that failed or stopped, and a note for the rest. A step
// in vouched (accepted on the Deleter's vouch, with no probe: libs#121) says
// so in its did-delete's Detail and in its warning.
func (r *runner) reapRows(sc string, p *footprint.Plan, out *footprint.Result, vouched []int) {
	unprobed := make(map[int]bool, len(vouched))
	for _, i := range vouched {
		unprobed[i] = true
	}
	for i, a := range out.Actions {
		res := p.Steps[i].Resource
		detail := ""
		if unprobed[i] {
			detail = "deleted with no probe: " + vouchedWhy
		}
		switch a.Outcome {
		case footprint.OutcomeDeleted:
			r.did(Action{Kind: KindDelete, Scope: sc, Region: res.Region, Target: a.ARN, Type: a.Type, Name: a.Name, Detail: detail})
		case footprint.OutcomeFailed, footprint.OutcomeStopped:
			if unprobed[i] {
				r.warn("%s: %s: %s, with no probe (footprint.ErrNoProbeVouched): %v", sc, a.ARN, a.Reason, a.Err)
				continue
			}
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

// endLease ends the lease with end (Finish, Suspend or Release), on a
// leaseEndContext: a run its budget or its caller cut off still gives the
// lease back. See endLeaseOn.
func (r *runner) endLease(sc string, end func(context.Context) error, what string) bool {
	ectx, cancel := r.leaseEndContext()
	defer cancel()
	return r.endLeaseOn(ectx, sc, end, what)
}

// endLeaseOn ends the lease with end on ectx, tried leaseEndAttempts times.
// A lease lost meanwhile is its new holder's. One it cannot end stays live
// until it goes stale, which it warns about. After a Finish the scope's
// table is checked again: it may now be empty. It reports whether no lease
// of the run's is left: ended, or lost.
func (r *runner) endLeaseOn(ectx context.Context, sc string, end func(context.Context) error, what string) bool {
	key := lifecycle.ItemKey(r.o.Tool, sc)
	_, err := tryLease(ectx, func(c context.Context) (struct{}, error) { return struct{}{}, end(c) })
	switch {
	case err == nil:
		r.note("%s: lease %s", key, what)
		if region, rerr := r.o.Lifecycle.RegionFor(sc); rerr == nil {
			delete(r.tablesChecked, region)
		}
		return true
	case errors.Is(err, lifecycle.ErrLeaseLost):
		r.note("%s: the lease was taken over before it could be %s", key, firstWord(what))
		return true
	default:
		r.warn("%s: the lease could not be %s (%v): it stays held until it goes stale (%s)", key, firstWord(what), err, lifecycle.DefaultStaleAfter)
		return false
	}
}

// tryLease calls f on ectx up to leaseEndAttempts times, a leaseEndPause
// apart, until it succeeds, finds the lease lost or the item changed
// (ErrLeaseLost, ErrChanged: trying again changes nothing), or ectx ends.
func tryLease[T any](ectx context.Context, f func(context.Context) (T, error)) (T, error) {
	var v T
	var err error
	for attempt := 1; attempt <= leaseEndAttempts; attempt++ {
		v, err = call1(ectx, func() (T, error) { return f(ectx) })
		if err == nil || errors.Is(err, lifecycle.ErrLeaseLost) || errors.Is(err, lifecycle.ErrChanged) ||
			attempt == leaseEndAttempts || !pause(ectx, leaseEndPause) {
			break
		}
	}
	return v, err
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
// judgment is that no item is left anywhere). A claim not made removes that
// fence again (RemoveIfUnchanged: unless a creator changed it since), so that
// it does not keep the residue from being judged by the next run. Under the
// lease every scope's item is read again; any one back means the residue is
// needed again. In every case the global item it made is finished,
// restoring the absence it judged, and a residue delete that did not
// complete is tried again by the next run. It says why any of the residue is
// left ("" for none), which keeps the control region's table (table).
//
// The tool's residue marker mk (libs#118; nil for none) is cleared under the
// same lease, before its finish, once the residue is all removed: deleted
// now, or gone (or kept for good) already. With only the marker to clear,
// the lease is taken for it alone, and under it the residue is read again
// (report mode: nothing is deleted that the finish check did not probe); one
// that is back keeps the marker. A marker the caller may not clear
// (lifecycle ProbeClearResidue) is left, and with nothing else to do no
// lease is taken.
func (r *runner) residueReap(ctx context.Context, all []string, mk *lifecycle.Residue) string {
	o := &r.o
	sc := lifecycle.ScopeGlobal
	p, report := r.planned(ctx, sc, o.Residue)
	if p == nil || report == nil {
		return "its plan could not be made"
	}
	markerOnly := report.Count(footprint.OutcomeWouldDelete) == 0
	if markerOnly {
		r.reportRows(sc, p, report, "")
		left := residueLeftBy(report)
		if left != "" && mk != nil {
			r.markerKept(mk, left)
		}
		if left != "" || mk == nil {
			return left
		}
	}
	if why, _ := r.finishable(ctx, sc, p, report, false, nil); why != "" {
		if markerOnly {
			r.notTaken(r.markerAction(mk, ""), sc, nil, nil, why)
			return ""
		}
		r.notTaken(Action{}, sc, p, report, why)
		return "not taken: " + why
	}
	if mk != nil {
		if why := r.clearable(ctx); why != "" {
			if markerOnly {
				r.notTaken(r.markerAction(mk, ""), sc, nil, nil, why)
				return ""
			}
			r.note("residue marker %s: not cleared this run: %s", lifecycle.ResidueKey(mk.Tool), why)
			mk = nil
		}
	}
	key := lifecycle.ItemKey(o.Tool, sc)
	fence, err := call1(ctx, func() (lifecycle.Item, error) {
		return o.Lifecycle.SetIdleIfUnchanged(ctx, o.Tool, sc, lifecycle.Expect{})
	})
	if errors.Is(err, lifecycle.ErrChanged) || errors.Is(err, lifecycle.ErrInUse) {
		r.note("residue kept: %s appeared while it was judged", key)
		return key + " appeared while it was judged"
	}
	if err != nil {
		r.warn("residue: record %s idle to take its lease: %v", key, err)
		return "the global lease was not taken: " + err.Error()
	}
	lease, settled := r.claim(ctx, sc, 0, lifecycle.ExpectOf(fence, true), byFinish)
	if lease == nil {
		if settled {
			r.removeFence(sc, fence)
		} else {
			r.warn("residue: %s, recorded IDLE to fence the residue, may be left: the next run judges the residue only once it is gone", key)
		}
		return "the global lease was not claimed"
	}
	lctx, cancel := r.underLease(ctx)
	again := r.itemLeft(lctx, regionsOf(all), "residue needed again")
	cancel()
	if again != "" {
		r.endLease(sc, lease.Finish, "finished: the residue is needed again; the global item made to fence it is removed")
		return "needed again: " + again
	}
	// Under the lease, the residue's plan: deleted, or, with only the
	// marker to clear, read again (report mode, which heartbeats no lease).
	mode, el, done := footprint.ModeReap, lease, "finished: the residue is removed"
	if markerOnly {
		mode, el, done = footprint.ModeReport, nil, "finished: the residue is gone"
	}
	var res *footprint.Result
	d, _ := r.deleter()
	wctx, cancel := r.underLease(ctx)
	res, err = call1(wctx, func() (*footprint.Result, error) { return footprint.Execute(wctx, p, mode, d, el) })
	cancel()
	if res != nil && !markerOnly {
		r.reapRows(sc, p, res, nil)
	}
	switch {
	case errors.Is(err, lifecycle.ErrLeaseLost):
		r.note("%s: the lease was taken over (%v); stopped, and left to its new holder", sc, err)
		return "the global lease was taken over"
	case complete(p, res) && err == nil:
		if mk != nil {
			r.clearMarker(ctx, lease, mk)
		}
		r.endLease(sc, lease.Finish, done)
		return ""
	case markerOnly:
		back := notAllRemoved(res, err)
		if res != nil {
			back = backUnderLease(res)
		}
		r.note("residue marker %s kept: the residue is back under the lease (%s)", lifecycle.ResidueKey(mk.Tool), back)
		r.endLease(sc, lease.Finish, "finished: the residue is back; the next run removes it")
		return back
	}
	left := notAllRemoved(res, err)
	if mk != nil {
		r.markerKept(mk, left)
	}
	r.endLease(sc, lease.Finish, "finished: the residue is not all removed; the next run tries again")
	return left
}

// backUnderLease names the residue's steps a report-mode read under the
// lease found not gone (nor kept for good).
func backUnderLease(res *footprint.Result) string {
	var back []string
	for _, a := range res.Actions {
		switch a.Outcome {
		case footprint.OutcomeGone, footprint.OutcomeKept:
		default:
			back = append(back, stepName(a))
		}
	}
	return strings.Join(back, ", ")
}

// clearable is the finish check of a residue marker's clear: why the
// caller may not make it, or cannot tell (lifecycle ProbeClearResidue),
// or "" when it may. It writes nothing.
func (r *runner) clearable(ctx context.Context) string {
	_, err := call1(ctx, func() (struct{}, error) { return struct{}{}, r.o.Lifecycle.ProbeClearResidue(ctx, r.o.Tool) })
	switch {
	case err == nil:
		return ""
	case permission.Denied(err):
		return "may not clear the residue marker: " + err.Error()
	}
	return "cannot tell whether it may clear the residue marker: " + err.Error()
}

// clearMarker clears the tool's residue marker mk, as read, under lease,
// once the residue is gone: before the lease's end, and on the work's
// context under the lease (underLease), so that the end keeps its reserve.
// A marker written again since (a self-removal that left residue again), a
// lease lost, or a clear that fails leaves the marker, and with it the
// table, for the next run.
func (r *runner) clearMarker(ctx context.Context, lease *lifecycle.Lease, mk *lifecycle.Residue) {
	key := lifecycle.ResidueKey(mk.Tool)
	lctx, cancel := r.underLease(ctx)
	defer cancel()
	_, err := tryLease(lctx, func(c context.Context) (struct{}, error) { return struct{}{}, lease.ClearResidue(c, *mk) })
	switch {
	case err == nil:
		r.did(r.markerAction(mk, "the residue is gone"))
	case errors.Is(err, lifecycle.ErrChanged):
		r.note("residue marker %s kept: it was written again since it was read; the next run judges it again", key)
	case errors.Is(err, lifecycle.ErrLeaseLost):
		r.note("residue marker %s kept: the global lease was taken over before it was cleared", key)
	default:
		r.warn("residue marker %s not cleared (%v): it keeps the table that holds it, and the next run tries again", key, err)
	}
}

// notAllRemoved says why a residue reap that did not complete left some of
// the residue: the steps res leaves, or else err, or else that it stopped
// short.
func notAllRemoved(res *footprint.Result, err error) string {
	if res != nil {
		if left := residueLeftBy(res); left != "" {
			return left
		}
	}
	if err != nil {
		return "not all removed: " + err.Error()
	}
	return "not all removed"
}

// removeFence removes the global item the residue recorded IDLE to fence
// itself, once its claim was not made (and no lease of it is left), on a
// leaseEndContext: unless a creator changed it since, which makes it theirs.
// One it cannot remove keeps the next run from judging the residue until it
// is gone, which it warns about.
func (r *runner) removeFence(sc string, fence lifecycle.Item) {
	o := &r.o
	key := lifecycle.ItemKey(o.Tool, sc)
	ectx, cancel := r.leaseEndContext()
	defer cancel()
	_, err := tryLease(ectx, func(c context.Context) (struct{}, error) {
		return struct{}{}, o.Lifecycle.RemoveIfUnchanged(c, o.Tool, sc, lifecycle.ExpectOf(fence, true))
	})
	switch {
	case err == nil:
		r.note("residue: %s, recorded IDLE to fence the residue, is removed: its claim was not made, or was given back", key)
	case errors.Is(err, lifecycle.ErrChanged):
		r.note("residue: %s changed since it was recorded to fence the residue; left to whoever changed it", key)
	default:
		r.warn("residue: %s, recorded IDLE to fence the residue, could not be removed (%v): the next run judges the residue only once it is gone", key, err)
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
