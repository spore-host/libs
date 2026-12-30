package lastmile_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/smithy-go"

	"github.com/spore-host/libs/footprint"
	"github.com/spore-host/libs/lastmile"
	"github.com/spore-host/libs/lifecycle"
	"github.com/spore-host/libs/lifecycle/lifecycletest"
	"github.com/spore-host/libs/permission"
	"github.com/spore-host/libs/tags"
)

// reaper is a Deleter and a footprint.Prober over the world's footprint: it
// re-reads a resource from the footprint (gone once deleted), deletes by
// recording, and answers CanDelete as can says (nil by default).
type reaper struct {
	w        *world
	mu       sync.Mutex
	gone     map[string]bool
	deleted  []string
	probed   []string
	can      func(footprint.Resource) error
	del      func(ctx context.Context, r footprint.Resource) error
	describe func(footprint.Resource)
}

func newReaper(w *world) *reaper { return &reaper{w: w, gone: map[string]bool{}} }

func (d *reaper) Describe(_ context.Context, r footprint.Resource) (footprint.Resource, error) {
	d.mu.Lock()
	hook := d.describe
	gone := d.gone[r.ARN]
	d.mu.Unlock()
	if hook != nil {
		hook(r)
	}
	if gone {
		return footprint.Resource{}, footprint.ErrNotFound
	}
	for _, x := range d.w.report.Resources {
		if x.ARN == r.ARN {
			return x, nil
		}
	}
	return footprint.Resource{}, footprint.ErrNotFound
}

func (d *reaper) Delete(ctx context.Context, r footprint.Resource) error {
	d.mu.Lock()
	del := d.del
	d.mu.Unlock()
	if del != nil {
		if err := del(ctx, r); err != nil {
			return err
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.deleted = append(d.deleted, r.ARN)
	d.gone[r.ARN] = true
	return nil
}

func (d *reaper) CanDelete(_ context.Context, r footprint.Resource) error {
	d.mu.Lock()
	d.probed = append(d.probed, r.ARN)
	can := d.can
	d.mu.Unlock()
	if can != nil {
		return can(r)
	}
	return nil
}

func (d *reaper) deletes() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.deleted...)
}

func (d *reaper) probes() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.probed...)
}

// reap is the options of a reap-mode run with d as the Deleter.
func reap(d footprint.Deleter) func(*lastmile.Options) {
	return func(o *lastmile.Options) {
		o.Mode = lastmile.ModeReap
		o.Deleter = d
	}
}

func denied(what string) error {
	return fmt.Errorf("%s: %w", what, permission.ErrDenied)
}

func ddbErr(code string) error { return &smithy.GenericAPIError{Code: code, Message: code} }

const (
	westPoller = "arn:aws:lambda:us-west-2:123456789012:function:lagotto-poller"
	westRule   = "arn:aws:events:us-west-2:123456789012:rule/lagotto-tick"
)

// stale brings west to a teardown whose holder died.
func (w *world) stale() {
	w.t.Helper()
	w.claim(west)
	w.advance(lifecycle.DefaultStaleAfter + time.Minute)
}

func (w *world) item(scope string) (lifecycle.Item, bool) {
	w.t.Helper()
	it, ok, err := w.backend.Get(ctx, tool, scope)
	if err != nil {
		w.t.Fatal(err)
	}
	return it, ok
}

// creatorDoesNotWait checks that a creator's MarkActive in scope goes ahead
// at once: no live lease, no sentinel (the world's Sleep advances its clock).
func (w *world) creatorDoesNotWait(scope string) {
	w.t.Helper()
	before := w.clock()
	if err := w.client("creator").MarkActive(ctx, tool, scope); err != nil {
		w.t.Fatalf("creator: %v", err)
	}
	if waited := w.clock().Sub(before); waited != 0 {
		w.t.Errorf("a creator waited %s: the last mile left a lease or sentinel behind", waited)
	}
}

// --- resume ---------------------------------------------------------------

// TestReapResumesAStaleTeardown (libs#79): with every check passed, reap mode
// takes the dead holder's lease over as judged, deletes what the guard lets
// it (not the legacy-name match), finishes the item and closes the table it
// leaves empty.
func TestReapResumesAStaleTeardown(t *testing.T) {
	w := newWorld(t)
	w.stale()
	d := newReaper(w)
	r := lastmile.Run(ctx, w.opts(reap(d)))

	if r.Mode != lastmile.ModeReap || len(r.Warnings) != 0 {
		t.Fatalf("mode %q, warnings %v", r.Mode, r.Warnings)
	}
	if got := d.deletes(); !reflect.DeepEqual(got, []string{westPoller, westRule}) {
		t.Errorf("deleted %v, want the two tagged west resources", got)
	}
	if got := d.probes(); !reflect.DeepEqual(got, []string{westPoller, westRule}) {
		t.Errorf("probed %v, want each delete once, before the claim", got)
	}
	k := kinds(r.Did)
	if !reflect.DeepEqual(k[lastmile.KindResumeTeardown], []string{lifecycle.ItemKey(tool, west)}) ||
		!reflect.DeepEqual(k[lastmile.KindDelete], []string{westPoller, westRule}) ||
		!reflect.DeepEqual(k[lastmile.KindCloseTable], []string{lifecycle.TableName}) {
		t.Errorf("did %v", r.Did)
	}
	if len(r.WouldDo) != 0 {
		t.Errorf("would %v, want nothing left undone", r.WouldDo)
	}
	if _, ok := w.item(west); ok {
		t.Error("the resumed teardown's item is still there: not finished")
	}
	if dels := w.fakes[west].Deletions(); len(dels) != 1 || dels[0].Table != lifecycle.TableName {
		t.Errorf("west table deletions %v, want the emptied lifecycle table", dels)
	}
	if !has(r.Notes, "lagotto-old: kept") {
		t.Errorf("the legacy-name match is not noted kept: %v", r.Notes)
	}
	if !strings.Contains(r.Summary(), "lastmile REAP tool=lagotto account=123456789012 would=0 did=4") {
		t.Errorf("Summary = %q", r.Summary())
	}
	// libs#110: the run deleted two resources and closed the table, so the
	// tool prints one line, whatever its verbosity.
	if n := r.Notice(); !strings.HasPrefix(n, "lagotto: removed 3 unused lagotto resources (idle 24h): ") ||
		!strings.HasSuffix(n, "; set SPORE_LASTMILE=report to keep them") ||
		!strings.Contains(n, lifecycle.TableName+" ("+west+")") {
		t.Errorf("Notice = %q", n)
	}
}

// TestReapRefusesWhatItCannotFinish (libs#79 follow-up 1): the finish check.
// Each case is one reason the caller cannot carry the teardown to its end;
// none claims (the stale item is exactly as it was), none deletes, and the
// resume is reported not taken, with why. Up to the lease probe, none
// writes to the lifecycle table at all.
func TestReapRefusesWhatItCannotFinish(t *testing.T) {
	cases := []struct {
		name       string
		mod        func(w *world, d *reaper, o *lastmile.Options)
		why        string
		leaseProbe bool // the lease probe ran (its refused writes)
	}{
		{"may not delete", func(_ *world, d *reaper, _ *lastmile.Options) {
			d.can = func(r footprint.Resource) error {
				if r.ARN == westRule {
					return denied("events:DeleteRule")
				}
				return nil
			}
		}, "may not delete AWS::Events::Rule " + westRule, false},
		{"cannot tell whether it may delete", func(_ *world, d *reaper, _ *lastmile.Options) {
			d.can = func(footprint.Resource) error { return errors.New("cannot tell: throttled") }
		}, "cannot tell whether it may delete", false},
		{"a Deleter that is no Prober", func(w *world, _ *reaper, o *lastmile.Options) { o.Deleter = w.del },
			"cannot check its permissions without deleting", false},
		{"no Deleter", func(_ *world, _ *reaper, o *lastmile.Options) { o.Deleter = nil },
			"cannot check its permissions without deleting", false},
		{"a step in use", func(w *world, _ *reaper, _ *lastmile.Options) { w.report.Resources[1].Class = footprint.ClassActive },
			"would not finish", false},
		{"a footprint that failed", func(_ *world, _ *reaper, o *lastmile.Options) {
			o.Footprint = func(context.Context) (*footprint.Report, error) { return nil, errors.New("ec2 throttled") }
		}, "the footprint failed: ec2 throttled", false},
		{"a footprint with gaps", func(w *world, _ *reaper, _ *lastmile.Options) { w.report.Warnings = []string{"eu-west-1 unreachable"} },
			"the footprint is incomplete: eu-west-1 unreachable", false},
		{"no Footprint", func(_ *world, _ *reaper, o *lastmile.Options) { o.Footprint = nil }, "no Footprint", false},
		{"may not write the lease", func(w *world, _ *reaper, _ *lastmile.Options) {
			w.fakes[west].Err = func(op string, _ any) error {
				if op == "UpdateItem" {
					return ddbErr("AccessDeniedException")
				}
				return nil
			}
		}, "may not write the lease", true},
		{"may not finish the lease", func(w *world, _ *reaper, _ *lastmile.Options) {
			w.fakes[west].Err = func(op string, _ any) error {
				if op == "DeleteItem" {
					return ddbErr("AccessDeniedException")
				}
				return nil
			}
		}, "may not write the lease", true},
		{"cannot tell whether it may write the lease", func(w *world, _ *reaper, _ *lastmile.Options) {
			w.fakes[west].Err = func(op string, _ any) error {
				if op == "TransactWriteItems" {
					return ddbErr("ThrottlingException")
				}
				return nil
			}
		}, "cannot tell whether it may write the lease", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := newWorld(t)
			w.stale()
			d := newReaper(w)
			o := w.opts(reap(d))
			c.mod(w, d, &o)
			before, writes := w.raw(west, west), w.writes()
			r := lastmile.Run(ctx, o)

			if !reflect.DeepEqual(w.raw(west, west), before) {
				t.Errorf("the stale item changed: claimed\n before %v\n after  %v", before, w.raw(west, west))
			}
			if len(d.deletes()) != 0 || len(r.Did) != 0 {
				t.Errorf("deleted %v, did %v", d.deletes(), r.Did)
			}
			if _, del := w.del.counts(); del != 0 {
				t.Errorf("%d Delete calls", del)
			}
			resumes := kinds(r.WouldDo)[lastmile.KindResumeTeardown]
			if len(resumes) != 1 {
				t.Fatalf("would %v, want the resume reported", r.WouldDo)
			}
			for _, a := range r.WouldDo {
				if a.Kind == lastmile.KindResumeTeardown && (!strings.Contains(a.Detail, "not taken: ") || !strings.Contains(a.Detail, c.why)) {
					t.Errorf("resume detail %q, want not taken: ...%s...", a.Detail, c.why)
				}
			}
			if !c.leaseProbe && w.writes() != writes {
				t.Errorf("%d lifecycle writes before the lease probe", w.writes()-writes)
			}
			w.advance(lifecycle.DefaultStaleAfter) // the item stays as the dead holder left it
			if it, _ := w.item(west); it.State != lifecycle.StateTeardown {
				t.Errorf("state %s", it.State)
			}
		})
	}
}

// TestReapNeedsRoomInTheBudget: a claim is made only with room for the
// claim, the deletes and the lease's end (three reserves) left.
func TestReapNeedsRoomInTheBudget(t *testing.T) {
	w := newWorld(t)
	w.stale()
	d := newReaper(w)
	before := w.raw(west, west)
	r := lastmile.Run(ctx, w.opts(reap(d), func(o *lastmile.Options) {
		o.Budget = 400 * time.Millisecond // a 100 ms reserve
		o.Footprint = func(context.Context) (*footprint.Report, error) {
			time.Sleep(300 * time.Millisecond)
			return w.report, nil
		}
	}))
	if !reflect.DeepEqual(w.raw(west, west), before) || len(d.deletes()) != 0 {
		t.Fatalf("claimed with too little budget left: deleted %v", d.deletes())
	}
	if !has(r.Notes, "of the budget left, under the") && !has(r.Warnings, "budget exceeded") {
		t.Errorf("notes %v, warnings %v", r.Notes, r.Warnings)
	}
}

// TestReapGivesTheLeaseBack: once claimed, a teardown that does not finish
// never leaves a live lease for a creator to wait on.
func TestReapGivesTheLeaseBack(t *testing.T) {
	t.Run("a delete IAM refuses after all: suspended, grace kept", func(t *testing.T) {
		w := newWorld(t)
		w.stale()
		it0, _ := w.item(west)
		d := newReaper(w)
		d.del = func(_ context.Context, r footprint.Resource) error {
			if r.ARN == westRule {
				return errors.New("AccessDenied: explicit deny on the rule")
			}
			return nil
		}
		r := lastmile.Run(ctx, w.opts(reap(d)))
		it, ok := w.item(west)
		if !ok || it.State != lifecycle.StateIdle || !it.Incomplete || it.Lease != nil || !it.IdleSince.Equal(it0.IdleSince) {
			t.Fatalf("item %+v; want IDLE, incomplete, no lease, the grace kept", it)
		}
		if !has(r.Notes, "lease suspended") || !has(r.Warnings, "AccessDenied") {
			t.Errorf("notes %v, warnings %v", r.Notes, r.Warnings)
		}
		if got := d.deletes(); !reflect.DeepEqual(got, []string{westPoller}) {
			t.Errorf("deleted %v", got)
		}
		w.creatorDoesNotWait(west)
	})
	t.Run("in use at the delete, nothing deleted: released", func(t *testing.T) {
		w := newWorld(t)
		w.stale()
		d := newReaper(w)
		d.del = func(context.Context, footprint.Resource) error { return footprint.Refuse("in use: 2 live workers") }
		r := lastmile.Run(ctx, w.opts(reap(d)))
		it, _ := w.item(west)
		if it.State != lifecycle.StateActive || it.Lease != nil || !it.IdleSince.IsZero() {
			t.Fatalf("item %+v; want ACTIVE (activity found), no lease", it)
		}
		if !has(r.Notes, "lease released: something is in use") {
			t.Errorf("notes %v", r.Notes)
		}
		w.creatorDoesNotWait(west)
	})
	t.Run("the budget runs out mid-delete: suspended within it", func(t *testing.T) {
		w := newWorld(t)
		w.stale()
		d := newReaper(w)
		d.del = func(ctx context.Context, _ footprint.Resource) error {
			<-ctx.Done()
			return ctx.Err()
		}
		start := time.Now()
		r := lastmile.Run(ctx, w.opts(reap(d), func(o *lastmile.Options) { o.Budget = time.Second }))
		if el := time.Since(start); el > 1500*time.Millisecond {
			t.Errorf("Run took %s with a 1 s budget", el)
		}
		it, _ := w.item(west)
		if it.Lease != nil || it.State != lifecycle.StateIdle || !it.Incomplete {
			t.Fatalf("item %+v; want the lease given back (suspended)", it)
		}
		if !has(r.Notes, "lease suspended") {
			t.Errorf("notes %v, warnings %v", r.Notes, r.Warnings)
		}
		w.creatorDoesNotWait(west)
	})
	t.Run("a delete that ignores its context: suspended within the budget", func(t *testing.T) {
		w := newWorld(t)
		w.stale()
		release := make(chan struct{})
		t.Cleanup(func() { close(release) })
		d := newReaper(w)
		d.del = func(context.Context, footprint.Resource) error { <-release; return nil }
		start := time.Now()
		lastmile.Run(ctx, w.opts(reap(d), func(o *lastmile.Options) { o.Budget = time.Second }))
		if el := time.Since(start); el > 1500*time.Millisecond {
			t.Errorf("Run took %s with a 1 s budget", el)
		}
		if it, _ := w.item(west); it.Lease != nil {
			t.Fatalf("item %+v; want the lease given back", it)
		}
	})
	t.Run("the lease taken over mid-run: left to its new holder", func(t *testing.T) {
		w := newWorld(t)
		w.stale()
		d := newReaper(w)
		var once sync.Once
		d.describe = func(footprint.Resource) {
			// After the claim, a backstop sees activity: its Observe ends
			// the lease, and the next Step fails.
			if it, _ := w.item(west); it.Lease != nil && it.Lease.Owner == "cli" {
				once.Do(func() {
					if _, _, err := w.backend.Observe(ctx, tool, west, true); err != nil {
						t.Error(err)
					}
				})
			}
		}
		r := lastmile.Run(ctx, w.opts(reap(d)))
		if len(d.deletes()) != 0 {
			t.Errorf("deleted %v after losing the lease", d.deletes())
		}
		it, _ := w.item(west)
		if it.State != lifecycle.StateActive || it.Lease != nil {
			t.Errorf("item %+v; want the backstop's ACTIVE", it)
		}
		if !has(r.Notes, "the lease was taken over") {
			t.Errorf("notes %v", r.Notes)
		}
	})
}

// TestReapLeaseEnd: the lease's end is tried again, and one that cannot be
// made is a warning that names the wait; a caller that cancels Run mid-delete
// still has the lease given back.
func TestReapLeaseEnd(t *testing.T) {
	// failFinish makes the west Finish (its DeleteItem) fail n times once
	// armed; the probe's DeleteItem runs before the claim, unarmed.
	failFinish := func(w *world, d *reaper, n int, code string) *int {
		var mu sync.Mutex
		armed, fails := false, 0
		d.del = func(context.Context, footprint.Resource) error {
			mu.Lock()
			armed = true
			mu.Unlock()
			return nil
		}
		w.fakes[west].Err = func(op string, _ any) error {
			mu.Lock()
			defer mu.Unlock()
			if armed && op == "DeleteItem" && fails < n {
				fails++
				return ddbErr(code)
			}
			return nil
		}
		return &fails
	}
	t.Run("a throttled Finish is tried again", func(t *testing.T) {
		w := newWorld(t)
		w.stale()
		d := newReaper(w)
		fails := failFinish(w, d, 2, "ThrottlingException")
		r := lastmile.Run(ctx, w.opts(reap(d)))
		if _, ok := w.item(west); ok || *fails != 2 {
			t.Fatalf("item still there after %d failed tries; warnings %v", *fails, r.Warnings)
		}
		if !has(r.Notes, "lease finished") {
			t.Errorf("notes %v", r.Notes)
		}
	})
	t.Run("a Finish that never goes through: a warning naming the wait", func(t *testing.T) {
		w := newWorld(t)
		w.stale()
		d := newReaper(w)
		fails := failFinish(w, d, 100, "AccessDeniedException")
		r := lastmile.Run(ctx, w.opts(reap(d)))
		if *fails != 3 {
			t.Errorf("Finish tried %d times, want 3", *fails)
		}
		if !has(r.Warnings, "the lease could not be finished") || !has(r.Warnings, "stays held until it goes stale (20m0s)") {
			t.Errorf("warnings %v", r.Warnings)
		}
	})
	t.Run("a caller that cancels mid-delete: the lease is given back", func(t *testing.T) {
		w := newWorld(t)
		w.stale()
		d := newReaper(w)
		cctx, cancel := context.WithCancel(ctx)
		defer cancel()
		d.del = func(dctx context.Context, _ footprint.Resource) error {
			cancel()
			<-dctx.Done()
			return dctx.Err()
		}
		// The fake does not honour a context; DynamoDB does. So check that
		// no write was sent on one already done.
		var mu sync.Mutex
		var onDone []string
		w.fakes[west].Hook = func(hctx context.Context, op string) {
			if hctx.Err() != nil {
				mu.Lock()
				onDone = append(onDone, op)
				mu.Unlock()
			}
		}
		r := lastmile.Run(cctx, w.opts(reap(d)))
		it, _ := w.item(west)
		if it.Lease != nil || it.State != lifecycle.StateIdle || !it.Incomplete {
			t.Fatalf("item %+v; want suspended; notes %v warnings %v", it, r.Notes, r.Warnings)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(onDone) != 0 {
			t.Errorf("sent %v on a cancelled context: DynamoDB would refuse them, leaving the lease live", onDone)
		}
		w.creatorDoesNotWait(west)
	})
}

// TestReapResumeIsAsJudged: the resume claims the item exactly as it judged
// it (ClaimIfUnchanged with the item it read), so whatever changed it since
// wins; nothing is claimed or deleted.
func TestReapResumeIsAsJudged(t *testing.T) {
	cases := []struct {
		name    string
		between func(w *world) error
	}{
		{"a creator took the stale lease over", func(w *world) error {
			return w.client("creator").MarkActive(ctx, tool, west)
		}},
		// The dangerous one: the item is claimable again, but only a grace
		// after its new idleSince; a claim on it as it now stands, with the
		// no-grace claim a stale TEARDOWN gets, would skip that grace.
		{"a creator came and went, and a backstop recorded it idle again", func(w *world) error {
			if err := w.client("creator").MarkActive(ctx, tool, west); err != nil {
				return err
			}
			w.advance(lifecycle.DefaultMarkBound + time.Minute)
			_, _, err := w.backend.Observe(ctx, tool, west, false)
			return err
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := newWorld(t)
			w.stale()
			d := newReaper(w)
			var once sync.Once
			d.can = func(footprint.Resource) error {
				var err error
				once.Do(func() { err = c.between(w) })
				return err
			}
			r := lastmile.Run(ctx, w.opts(reap(d)))
			if len(d.deletes()) != 0 || len(r.Did) != 0 {
				t.Fatalf("deleted %v, did %v", d.deletes(), r.Did)
			}
			if !has(r.Notes, "not claimed") {
				t.Errorf("notes %v", r.Notes)
			}
			if it, _ := w.item(west); it.Lease != nil || it.State == lifecycle.StateTeardown {
				t.Errorf("the item after the run: %+v", it)
			}
		})
	}
}

// --- NoTeardown ------------------------------------------------------------

func TestNoTeardownScopesAreLeftToTheTool(t *testing.T) {
	for _, mode := range []lastmile.Mode{lastmile.ModeReport, lastmile.ModeReap} {
		t.Run(string(mode), func(t *testing.T) {
			w := newWorld(t)
			w.stale()
			d := newReaper(w)
			before := w.raw(west, west)
			r := lastmile.Run(ctx, w.opts(reap(d), func(o *lastmile.Options) {
				o.Mode = mode
				o.NoTeardown = []string{west, lifecycle.ScopeGlobal}
				o.FullVisibility = true
				o.Activity = func(context.Context, string) (bool, error) { return false, nil }
			}))
			if len(kinds(r.WouldDo)[lastmile.KindResumeTeardown]) != 0 || len(r.Did) != 0 || len(d.deletes()) != 0 {
				t.Errorf("would %v, did %v", r.WouldDo, r.Did)
			}
			if !reflect.DeepEqual(w.raw(west, west), before) {
				t.Error("the stale item changed")
			}
			if !has(r.Notes, lifecycle.ItemKey(tool, west)+": lease held by backstop went stale") || !has(r.Notes, "NoTeardown") {
				t.Errorf("notes %v", r.Notes)
			}
			if !has(r.Notes, lifecycle.ItemKey(tool, lifecycle.ScopeGlobal)+": idle check skipped: lagotto tears this scope down itself") {
				t.Errorf("the global idle check is not skipped: %v", r.Notes)
			}
			if _, ok := w.item(lifecycle.ScopeGlobal); ok {
				t.Error("an idle Observe made the global item")
			}
		})
	}
}

// --- idle teardown (FullVisibility) ------------------------------------------

func TestReapIdleTeardown(t *testing.T) {
	sp := tags.ToolSpawn
	key := lifecycle.ItemKey(sp, west)
	sg := "arn:aws:ec2:us-west-2:123456789012:security-group/sg-1"
	setup := func(t *testing.T) (*world, *reaper) {
		w := newWorld(t)
		w.report = footprint.NewReport(sp, account, t0)
		r := res(sg, "AWS::EC2::SecurityGroup", west, "spawn-sg", footprint.OwnershipTagged, footprint.ClassResidue)
		r.Tags = tags.For(sp, west, t0, "")
		w.report.Resources = []footprint.Resource{r}
		if err := w.backend.MarkActive(ctx, sp, west); err != nil {
			t.Fatal(err)
		}
		w.advance(lifecycle.DefaultMarkBound + time.Hour) // its creator is long done
		return w, newReaper(w)
	}
	var activeCalls int
	opts := func(w *world, d *reaper, active func(n int) (bool, error)) lastmile.Options {
		activeCalls = 0
		return w.opts(reap(d), func(o *lastmile.Options) {
			o.Tool, o.FullVisibility = sp, true
			o.Regions = []string{west}
			o.Patterns = []footprint.NamePattern{footprint.MustPattern("", "spawn-.*")}
			o.Activity = func(_ context.Context, sc string) (bool, error) {
				if sc != west {
					return false, nil
				}
				activeCalls++
				return active(activeCalls)
			}
		})
	}
	idle := func(int) (bool, error) { return false, nil }
	item := func(w *world) (lifecycle.Item, bool) {
		it, ok, err := w.backend.Get(ctx, sp, west)
		if err != nil {
			t.Fatal(err)
		}
		return it, ok
	}

	t.Run("observed idle, then torn down a grace later", func(t *testing.T) {
		w, d := setup(t)
		r := lastmile.Run(ctx, opts(w, d, idle))
		it, _ := item(w)
		if it.State != lifecycle.StateIdle || !it.IdleSince.Equal(w.clock()) {
			t.Fatalf("after the first run: %+v; want IDLE since now (reap's Observe starts the grace)", it)
		}
		if !has(r.Notes, key+": idle for 0s of the 24h0m0s grace (Observe started it now)") || len(r.Did) != 0 {
			t.Errorf("notes %v, did %v", r.Notes, r.Did)
		}
		w.advance(grace - time.Minute)
		r = lastmile.Run(ctx, opts(w, d, idle))
		if len(r.Did) != 0 || !has(r.Notes, "idle for 23h59m0s of the 24h0m0s grace") {
			t.Fatalf("inside the grace: did %v, notes %v", r.Did, r.Notes)
		}
		w.advance(lastmile.DefaultMinInterval)
		r = lastmile.Run(ctx, opts(w, d, idle))
		if got := d.deletes(); !reflect.DeepEqual(got, []string{sg}) {
			t.Errorf("deleted %v", got)
		}
		if k := kinds(r.Did); !reflect.DeepEqual(k[lastmile.KindIdleTeardown], []string{key}) {
			t.Errorf("did %v", r.Did)
		}
		if activeCalls != 2 {
			t.Errorf("Activity read %d times in the teardown run, want 2 (before the claim, and under the lease)", activeCalls)
		}
		if _, ok := item(w); ok {
			t.Error("the item is still there: not finished")
		}
	})
	t.Run("activity under the lease: released, nothing deleted", func(t *testing.T) {
		w, d := setup(t)
		lastmile.Run(ctx, opts(w, d, idle))
		w.advance(grace + time.Hour)
		r := lastmile.Run(ctx, opts(w, d, func(n int) (bool, error) { return n > 1, nil }))
		if len(d.deletes()) != 0 {
			t.Errorf("deleted %v", d.deletes())
		}
		it, _ := item(w)
		if it.State != lifecycle.StateActive || it.Lease != nil {
			t.Errorf("item %+v; want released ACTIVE", it)
		}
		if !has(r.Notes, "lease released: activity under the lease") {
			t.Errorf("notes %v", r.Notes)
		}
	})
	t.Run("an activity read that fails under the lease counts as active", func(t *testing.T) {
		w, d := setup(t)
		lastmile.Run(ctx, opts(w, d, idle))
		w.advance(grace + time.Hour)
		lastmile.Run(ctx, opts(w, d, func(n int) (bool, error) {
			if n > 1 {
				return false, errors.New("ec2 throttled")
			}
			return false, nil
		}))
		if len(d.deletes()) != 0 {
			t.Errorf("deleted %v", d.deletes())
		}
		if it, _ := item(w); it.Lease != nil {
			t.Errorf("item %+v; want the lease given back", it)
		}
	})
	t.Run("active: recorded ACTIVE, as a backstop does", func(t *testing.T) {
		w, d := setup(t)
		lastmile.Run(ctx, opts(w, d, idle)) // IDLE since now
		w.advance(lastmile.DefaultMinInterval)
		r := lastmile.Run(ctx, opts(w, d, func(int) (bool, error) { return true, nil }))
		it, _ := item(w)
		if it.State != lifecycle.StateActive || !it.IdleSince.IsZero() {
			t.Errorf("item %+v; want ACTIVE, the grace stopped", it)
		}
		if !has(r.Notes, key+": active") {
			t.Errorf("notes %v", r.Notes)
		}
	})
	t.Run("the finish check refuses: observed, not claimed", func(t *testing.T) {
		w, d := setup(t)
		lastmile.Run(ctx, opts(w, d, idle))
		w.advance(grace + time.Hour)
		d.can = func(footprint.Resource) error { return denied("ec2:DeleteSecurityGroup") }
		r := lastmile.Run(ctx, opts(w, d, idle))
		it, _ := item(w)
		if it.State != lifecycle.StateIdle || it.Lease != nil || len(d.deletes()) != 0 {
			t.Errorf("item %+v, deleted %v", it, d.deletes())
		}
		if len(kinds(r.WouldDo)[lastmile.KindIdleTeardown]) != 1 || !has(r.Notes, "not claimed: may not delete") {
			t.Errorf("would %v, notes %v", r.WouldDo, r.Notes)
		}
	})
	t.Run("no item and nothing in the footprint: nothing written", func(t *testing.T) {
		w := newWorld(t)
		w.report = footprint.NewReport(sp, account, t0)
		d := newReaper(w)
		writes := w.writes()
		lastmile.Run(ctx, opts(w, d, idle))
		if w.writes() != writes {
			t.Errorf("%d lifecycle writes: an Observe made an item (and a table) for nothing", w.writes()-writes)
		}
	})
}

// --- residue -----------------------------------------------------------------

func TestReapResidue(t *testing.T) {
	residue := func(d *reaper) func(*lastmile.Options) {
		return func(o *lastmile.Options) {
			o.Mode, o.Deleter = lastmile.ModeReap, d
			o.Residue = []footprint.Resource{invokeRole()}
		}
	}
	// A world with no lagotto item left anywhere, the control region's table
	// still there (another tool's item in it).
	setup := func(t *testing.T) (*world, *reaper) {
		w := newWorld(t)
		w.report.Resources = append(w.report.Resources, invokeRole())
		if err := w.backend.MarkActive(ctx, tags.ToolSpawn, east); err != nil {
			t.Fatal(err)
		}
		return w, newReaper(w)
	}

	t.Run("removed under the global lease, which is then gone", func(t *testing.T) {
		w, d := setup(t)
		r := lastmile.Run(ctx, w.opts(residue(d)))
		if got := d.deletes(); !reflect.DeepEqual(got, []string{invokeRole().ARN}) {
			t.Fatalf("deleted %v; warnings %v, notes %v", got, r.Warnings, r.Notes)
		}
		if _, ok := w.item(lifecycle.ScopeGlobal); ok {
			t.Error("the global item made to fence the residue is still there")
		}
		if !has(r.Notes, "lease finished: the residue is removed") {
			t.Errorf("notes %v", r.Notes)
		}
		w.creatorDoesNotWait(lifecycle.ScopeGlobal)
	})
	t.Run("needed again under the lease: nothing deleted, the fence removed", func(t *testing.T) {
		w, d := setup(t)
		d.can = func(footprint.Resource) error {
			// A creator marks a region after the judgment.
			return w.client("creator").MarkActive(ctx, tool, west)
		}
		r := lastmile.Run(ctx, w.opts(residue(d)))
		if len(d.deletes()) != 0 {
			t.Errorf("deleted %v", d.deletes())
		}
		if _, ok := w.item(lifecycle.ScopeGlobal); ok {
			t.Error("the fence item is left")
		}
		if !has(r.Notes, "residue needed again: "+lifecycle.ItemKey(tool, west)+" remains") {
			t.Errorf("notes %v", r.Notes)
		}
	})
	t.Run("a creator that marks the global scope first wins", func(t *testing.T) {
		w, d := setup(t)
		d.can = func(footprint.Resource) error {
			return w.client("creator").MarkActive(ctx, tool, lifecycle.ScopeGlobal)
		}
		r := lastmile.Run(ctx, w.opts(residue(d)))
		if len(d.deletes()) != 0 {
			t.Errorf("deleted %v", d.deletes())
		}
		if it, ok := w.item(lifecycle.ScopeGlobal); !ok || it.State != lifecycle.StateActive {
			t.Errorf("the creator's global item: %+v %v", it, ok)
		}
		if !has(r.Notes, "appeared while it was judged") {
			t.Errorf("notes %v", r.Notes)
		}
	})
	t.Run("may not delete it: no write at all", func(t *testing.T) {
		w, d := setup(t)
		d.can = func(footprint.Resource) error { return denied("iam:DeleteRole") }
		writes := w.writes()
		r := lastmile.Run(ctx, w.opts(residue(d)))
		if len(d.deletes()) != 0 || w.writes() != writes {
			t.Errorf("deleted %v, %d writes", d.deletes(), w.writes()-writes)
		}
		if got := kinds(r.WouldDo)[lastmile.KindDelete]; !reflect.DeepEqual(got, []string{invokeRole().ARN}) {
			t.Errorf("would %v", r.WouldDo)
		}
	})
	t.Run("no control-region table to hold the lease: not taken, none made", func(t *testing.T) {
		w := newWorld(t)
		w.report.Resources = append(w.report.Resources, invokeRole())
		d := newReaper(w)
		r := lastmile.Run(ctx, w.opts(residue(d)))
		if len(d.deletes()) != 0 || w.fakes[east].Status(lifecycle.TableName) != "" {
			t.Errorf("deleted %v, east table %q", d.deletes(), w.fakes[east].Status(lifecycle.TableName))
		}
		if !has(r.Notes, "not claimed: cannot tell whether it may write the lease") {
			t.Errorf("notes %v", r.Notes)
		}
	})
	t.Run("another tool claims it at the re-check: not deleted, that tool named", func(t *testing.T) {
		w, d := setup(t)
		for i, x := range w.report.Resources {
			if x.ARN == invokeRole().ARN {
				live := tags.For(tags.ToolSpawn, lifecycle.ScopeGlobal, t0, "")
				delete(live, tags.ManagedBy)
				live["lagotto:managed"], live["spawn:managed"] = "cli", "true"
				w.report.Resources[i].Tags = live
			}
		}
		r := lastmile.Run(ctx, w.opts(residue(d)))
		if len(d.deletes()) != 0 {
			t.Errorf("deleted %v", d.deletes())
		}
		if !has(r.Notes, "changed since the plan: also claimed by spawn (spawn:managed)") {
			t.Errorf("notes %v", r.Notes)
		}
	})
}

// --- tables ------------------------------------------------------------------

func TestReapClosesAnEmptyTable(t *testing.T) {
	setup := func(t *testing.T) *world {
		w := newWorld(t)
		w.fakes[eu] = lifecycletest.New()
		w.finish(eu)
		return w
	}
	regions := func(o *lastmile.Options) { o.Regions = []string{east, west, eu} }
	t.Run("closed", func(t *testing.T) {
		w := setup(t)
		r := lastmile.Run(ctx, w.opts(reap(newReaper(w)), regions))
		if dels := w.fakes[eu].Deletions(); len(dels) != 1 {
			t.Fatalf("eu deletions %v; notes %v warnings %v", dels, r.Notes, r.Warnings)
		}
		if k := kinds(r.Did); !reflect.DeepEqual(k[lastmile.KindCloseTable], []string{lifecycle.TableName}) {
			t.Errorf("did %v", r.Did)
		}
	})
	t.Run("may not delete the table: no sentinel written", func(t *testing.T) {
		w := setup(t)
		w.fakes[eu].Err = func(op string, in any) error {
			if d, ok := in.(*dynamodb.DeleteTableInput); ok && aws.ToString(d.TableName) != lifecycle.TableName {
				return ddbErr("AccessDeniedException")
			}
			return nil
		}
		r := lastmile.Run(ctx, w.opts(reap(newReaper(w)), regions))
		if w.fakes[eu].Status(lifecycle.TableName) == "" || len(w.fakes[eu].Deletions()) != 0 {
			t.Fatal("closed a table it may not delete")
		}
		if w.fakes[eu].Item(lifecycle.TableName, lifecycle.SentinelKey) != nil {
			t.Error("a sentinel is left")
		}
		var a lastmile.Action
		for _, x := range r.WouldDo {
			if x.Kind == lastmile.KindCloseTable {
				a = x
			}
		}
		if !strings.Contains(a.Detail, "not taken: may not close it") {
			t.Errorf("would %v", r.WouldDo)
		}
		w.creatorDoesNotWait(eu)
	})
	t.Run("the table of a tool item another tool still has: kept", func(t *testing.T) {
		w := newWorld(t)
		if err := w.backend.MarkActive(ctx, tags.ToolSpawn, west); err != nil {
			t.Fatal(err)
		}
		lastmile.Run(ctx, w.opts(reap(newReaper(w))))
		if w.fakes[west].Status(lifecycle.TableName) == "" {
			t.Error("closed a table spawn still uses")
		}
	})
}

// TestReapModeDoesIt drives TestReportModeChangesNothing's state in reap
// mode: what report mode said it would do, reap mode does.
func TestReapModeDoesIt(t *testing.T) {
	w := newWorld(t)
	w.report.Resources = append(w.report.Resources, invokeRole())
	if err := w.backend.MarkActive(ctx, tool, lifecycle.ScopeGlobal); err != nil {
		t.Fatal(err)
	}
	if _, _, err := w.backend.Observe(ctx, tool, lifecycle.ScopeGlobal, false); err != nil {
		t.Fatal(err)
	}
	w.claim(west)
	w.advance(lifecycle.DefaultStaleAfter + time.Minute)
	w.fakes[eu] = lifecycletest.New()
	w.finish(eu)
	w.advance(time.Minute)
	d := newReaper(w)
	r := lastmile.Run(ctx, w.opts(reap(d), func(o *lastmile.Options) {
		o.Regions = []string{east, west, eu}
		o.FullVisibility = true
		o.Activity = func(context.Context, string) (bool, error) { return false, nil }
		o.Residue = []footprint.Resource{invokeRole()}
	}))
	k := kinds(r.Did)
	if len(k[lastmile.KindResumeTeardown]) != 1 || len(k[lastmile.KindIdleTeardown]) != 1 {
		t.Errorf("did %v; would %v; notes %v; warnings %v", r.Did, r.WouldDo, r.Notes, r.Warnings)
	}
	if !has(d.deletes(), invokeRole().ARN) || !has(d.deletes(), westPoller) {
		t.Errorf("deleted %v", d.deletes())
	}
	if len(w.fakes[eu].Deletions()) != 1 {
		t.Error("eu's empty table not closed")
	}
}

// --- due-check, backoff, mode ------------------------------------------------

func TestDue(t *testing.T) {
	w := newWorld(t)
	o := w.opts()
	if ok, why := lastmile.Due(o); !ok {
		t.Fatalf("no state file: not due (%s)", why)
	}
	lastmile.Run(ctx, o)
	bare := lastmile.Options{Tool: tool, Account: account, StatePath: w.statePath(), Now: w.clock}
	for name, opt := range map[string]lastmile.Options{"with Regions": o, "without Regions": bare} {
		if ok, why := lastmile.Due(opt); ok || !strings.HasPrefix(why, "rate-limited: checked within 6h0m0s; next due 2026-11-16T18:00:00Z") {
			t.Errorf("%s, right after a run: due %v, %q", name, ok, why)
		}
	}
	// A region not checked yet is due when Regions say so; without them
	// the global scope's record stands for the run.
	more := o
	more.Regions = append(more.Regions, eu)
	if ok, _ := lastmile.Due(more); !ok {
		t.Error("a region never checked is not due")
	}
	// Another tool and account have their own records.
	other := bare
	other.Tool = tags.ToolSpawn
	if ok, _ := lastmile.Due(other); !ok {
		t.Error("another tool's run suppressed spawn's")
	}
	w.advance(lastmile.DefaultMinInterval)
	if ok, why := lastmile.Due(bare); !ok {
		t.Errorf("6 h later: not due (%s)", why)
	}
	if ok, why := lastmile.Due(lastmile.Options{Tool: tool, StatePath: w.statePath()}); ok || !strings.Contains(why, "Account missing") {
		t.Errorf("no account: %v %q", ok, why)
	}
	off := bare
	off.Mode = lastmile.ModeOff
	if ok, _ := lastmile.Due(off); ok {
		t.Error("off is due")
	}
}

// TestDueBacksOff (libs#79 follow-up 3): a run its budget cut off is not due
// again for RetryAfter, in Due as in Run, and a clock set back does not
// stop it.
func TestDueBacksOff(t *testing.T) {
	w := newWorld(t)
	stuck := true
	var mu sync.Mutex
	w.fakes[west].Hook = func(ctx context.Context, op string) {
		mu.Lock()
		s := stuck
		mu.Unlock()
		if s {
			<-ctx.Done()
		}
	}
	lastmile.Run(ctx, w.opts(func(o *lastmile.Options) { o.Budget = 50 * time.Millisecond }))
	mu.Lock()
	stuck = false
	mu.Unlock()
	bare := lastmile.Options{Tool: tool, Account: account, StatePath: w.statePath(), Now: w.clock}
	w.advance(30 * time.Minute)
	if ok, why := lastmile.Due(bare); ok || !strings.HasPrefix(why, "backing off: ") {
		t.Errorf("+30 min: due %v, %q", ok, why)
	}
	if r := lastmile.Run(ctx, w.opts()); r.Ran {
		t.Error("Run at +30 min did not back off")
	}
	short := bare
	short.RetryAfter = 20 * time.Minute
	if ok, _ := lastmile.Due(short); !ok {
		t.Error("RetryAfter is not honoured")
	}
	w.advance(time.Hour)
	if ok, why := lastmile.Due(bare); !ok {
		t.Errorf("+90 min: not due (%s)", why)
	}
	w.advance(-3 * time.Hour) // before the cut-off attempt
	if ok, why := lastmile.Due(bare); !ok {
		t.Errorf("a clock set back: not due (%s)", why)
	}
}

func TestModeFromEnvDefault(t *testing.T) {
	cases := []struct {
		set      bool
		val      string
		def      lastmile.Mode
		want     lastmile.Mode
		describe string
	}{
		{false, "", lastmile.ModeReap, lastmile.ModeReap, "unset, a reap default"},
		{true, "  ", lastmile.ModeReap, lastmile.ModeReap, "empty, a reap default"},
		{false, "", lastmile.ModeReport, lastmile.ModeReport, "unset, the report default"},
		{false, "", "bogus", lastmile.ModeReport, "unset, a bad default"},
		{true, "report", lastmile.ModeReap, lastmile.ModeReport, "report over a reap default"},
		{true, "OFF", lastmile.ModeReap, lastmile.ModeOff, "off over a reap default"},
		{true, "reap", lastmile.ModeReport, lastmile.ModeReap, "reap asked for"},
		{true, "yolo", lastmile.ModeReap, lastmile.ModeReport, "a typo never reaps"},
	}
	for _, c := range cases {
		t.Run(c.describe, func(t *testing.T) {
			if c.set {
				t.Setenv(lastmile.EnvVar, c.val)
			} else {
				t.Setenv(lastmile.EnvVar, "x")
				if err := os.Unsetenv(lastmile.EnvVar); err != nil {
					t.Fatal(err)
				}
			}
			if got := lastmile.ModeFromEnvDefault(c.def); got != c.want {
				t.Errorf("ModeFromEnvDefault(%q) with %v %q = %q, want %q", c.def, c.set, c.val, got, c.want)
			}
		})
	}
}
