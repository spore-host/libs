package lastmile_test

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"github.com/spore-host/libs/footprint"
	"github.com/spore-host/libs/lastmile"
	"github.com/spore-host/libs/lifecycle"
	"github.com/spore-host/libs/lifecycle/lifecycletest"
	"github.com/spore-host/libs/tags"
)

// The review fixes of libs#79: a claim whose answer is lost or late leaves no
// lease; the budget is checked again right before the claim; the work under
// a lease leaves the lease's end its reserve.

// answers is a region's fake as the CLI's client sees it, with the claim's
// write (writeKind "claim") answered as the test says: before runs first (a
// non-nil error is the answer, and the write is not sent), then the fake
// applies the write, and after turns its answer into the one returned.
type answers struct {
	*lifecycletest.Fake
	before func(ctx context.Context) error
	after  func(ctx context.Context, err error) error
}

func (a *answers) UpdateItem(ctx context.Context, in *dynamodb.UpdateItemInput, opt ...func(*dynamodb.Options)) (*dynamodb.UpdateItemOutput, error) {
	if writeKind("UpdateItem", in) != "claim" {
		return a.Fake.UpdateItem(ctx, in, opt...)
	}
	if a.before != nil {
		if err := a.before(ctx); err != nil {
			return nil, err
		}
	}
	out, err := a.Fake.UpdateItem(ctx, in, opt...)
	if a.after != nil {
		err = a.after(ctx, err)
	}
	return out, err
}

// cli is the CLI's client with region's fake behind a.
func (w *world) cli(region string, a *answers) *lifecycle.Client {
	w.t.Helper()
	a.Fake = w.fakes[region]
	c, err := lifecycle.New(lifecycle.Options{
		DynamoDB: func(r string) (lifecycle.API, error) {
			if r == region {
				return a, nil
			}
			f, ok := w.fakes[r]
			if !ok {
				return nil, errors.New("no such region " + r)
			}
			return f, nil
		},
		ControlRegion: east,
		Owner:         "cli",
		Now:           w.clock,
		Sleep:         func(ctx context.Context, d time.Duration) error { w.advance(d); return ctx.Err() },
	})
	if err != nil {
		w.t.Fatal(err)
	}
	return c
}

// applied answers the claim as lost after it applied.
func applied(answer error) func(context.Context, error) error {
	return func(_ context.Context, err error) error {
		if err != nil {
			return err
		}
		return answer
	}
}

// spawnIdleDue is a world whose spawn item in west has been idle past the
// grace, as the last mile's own idle Observe recorded it, with a footprint
// of one security group; opts runs its idle check in reap mode.
func spawnIdleDue(t *testing.T) (*world, *reaper, func(...func(*lastmile.Options)) lastmile.Options) {
	w := newWorld(t)
	sp := tags.ToolSpawn
	w.report = footprint.NewReport(sp, account, t0)
	sg := res("arn:aws:ec2:us-west-2:123456789012:security-group/sg-1", "AWS::EC2::SecurityGroup", west, "spawn-sg", footprint.OwnershipTagged, footprint.ClassResidue)
	sg.Tags = tags.For(sp, west, t0, "")
	w.report.Resources = []footprint.Resource{sg}
	if err := w.backend.MarkActive(ctx, sp, west); err != nil {
		t.Fatal(err)
	}
	w.advance(lifecycle.DefaultMarkBound + time.Hour)
	d := newReaper(w)
	opts := func(mod ...func(*lastmile.Options)) lastmile.Options {
		return w.opts(append([]func(*lastmile.Options){reap(d), func(o *lastmile.Options) {
			o.Tool, o.FullVisibility = sp, true
			o.Regions = []string{west}
			o.MinInterval = time.Minute
			o.Patterns = []footprint.NamePattern{footprint.MustPattern("", "spawn-.*")}
			o.Activity = func(context.Context, string) (bool, error) { return false, nil }
		}}, mod...)...)
	}
	lastmile.Run(ctx, opts()) // the idle Observe starts the grace
	w.advance(grace + time.Minute)
	if it, _, err := w.backend.Get(ctx, sp, west); err != nil || it.State != lifecycle.StateIdle {
		t.Fatalf("setup: %+v, %v", it, err)
	}
	return w, d, opts
}

// TestReapClaimAnswerLost (libs#79 review, item 1): a claim that applied but
// whose answer was lost (a dropped connection, or an SDK retry that met its
// own applied write and failed its condition) is found (AdoptLease) and given
// back: Suspend for a resume or an idle teardown, Finish for the residue's
// fence. Nothing is deleted, no lease is left, and a creator does not wait.
func TestReapClaimAnswerLost(t *testing.T) {
	answersLost := map[string]error{
		"connection reset":                        errors.New("read tcp: connection reset by peer"),
		"an SDK retry that met the applied write": &types.ConditionalCheckFailedException{Message: aws.String("The conditional request failed")},
	}
	for name, answer := range answersLost {
		t.Run("resume, "+name+": suspended, grace kept", func(t *testing.T) {
			w := newWorld(t)
			w.stale()
			it0, _ := w.item(west)
			d := newReaper(w)
			r := lastmile.Run(ctx, w.opts(reap(d), func(o *lastmile.Options) {
				o.Lifecycle = w.cli(west, &answers{after: applied(answer)})
			}))
			it, ok := w.item(west)
			if !ok || it.Lease != nil || it.State != lifecycle.StateIdle || !it.Incomplete || !it.IdleSince.Equal(it0.IdleSince) {
				t.Fatalf("item %+v; want IDLE, incomplete, no lease, the grace kept; notes %v warnings %v", it, r.Notes, r.Warnings)
			}
			if len(d.deletes()) != 0 || !has(r.Notes, "the claim applied though its answer was lost; its lease is given back") ||
				!has(r.Notes, "lease suspended: the claim's answer was lost") {
				t.Errorf("deleted %v; notes %v, warnings %v", d.deletes(), r.Notes, r.Warnings)
			}
			if hasAction(r.Did, lastmile.KindResumeTeardown, "") {
				t.Errorf("did %v: a claim given back is not a resume", r.Did)
			}
			w.creatorDoesNotWait(west)
		})
		t.Run("idle teardown, "+name+": suspended", func(t *testing.T) {
			w, d, opts := spawnIdleDue(t)
			r := lastmile.Run(ctx, opts(func(o *lastmile.Options) {
				o.Lifecycle = w.cli(west, &answers{after: applied(answer)})
			}))
			it, _, _ := w.backend.Get(ctx, tags.ToolSpawn, west)
			if it.Lease != nil || it.State != lifecycle.StateIdle || len(d.deletes()) != 0 || !has(r.Notes, "lease suspended: the claim's answer was lost") {
				t.Errorf("item %+v, deleted %v; notes %v, warnings %v", it, d.deletes(), r.Notes, r.Warnings)
			}
		})
		t.Run("residue, "+name+": the fence finished", func(t *testing.T) {
			w := newWorld(t)
			w.report.Resources = append(w.report.Resources, invokeRole())
			if err := w.backend.MarkActive(ctx, tags.ToolSpawn, east); err != nil {
				t.Fatal(err)
			}
			d := newReaper(w)
			r := lastmile.Run(ctx, w.opts(reap(d), func(o *lastmile.Options) {
				o.Residue = []footprint.Resource{invokeRole()}
				o.Lifecycle = w.cli(east, &answers{after: applied(answer)})
			}))
			if it, ok := w.item(lifecycle.ScopeGlobal); ok {
				t.Errorf("global item left: %+v; notes %v, warnings %v", it, r.Notes, r.Warnings)
			}
			if len(d.deletes()) != 0 || !has(r.Notes, "lease finished: the claim's answer was lost") {
				t.Errorf("deleted %v; notes %v, warnings %v", d.deletes(), r.Notes, r.Warnings)
			}
		})
	}
	t.Run("an error before the write is not tried again, and nothing is left", func(t *testing.T) {
		w := newWorld(t)
		w.stale()
		before := w.raw(west, west)
		var mu sync.Mutex
		sent := 0
		d := newReaper(w)
		r := lastmile.Run(ctx, w.opts(reap(d), func(o *lastmile.Options) {
			o.Lifecycle = w.cli(west, &answers{before: func(context.Context) error {
				mu.Lock()
				sent++
				mu.Unlock()
				return errors.New("dial tcp: i/o timeout")
			}})
		}))
		if sent != 1 || !reflect.DeepEqual(w.raw(west, west), before) || len(d.deletes()) != 0 || !has(r.Warnings, "claim: ") {
			t.Errorf("sent %d; deleted %v; warnings %v", sent, d.deletes(), r.Warnings)
		}
	})
	t.Run("a throttle is tried again, a pause apart", func(t *testing.T) {
		w := newWorld(t)
		w.stale()
		var mu sync.Mutex
		var at []time.Time
		d := newReaper(w)
		r := lastmile.Run(ctx, w.opts(reap(d), func(o *lastmile.Options) {
			o.Lifecycle = w.cli(west, &answers{before: func(context.Context) error {
				mu.Lock()
				defer mu.Unlock()
				at = append(at, time.Now())
				if len(at) < 3 {
					return throttled
				}
				return nil
			}})
		}))
		if len(at) != 3 || len(d.deletes()) != 2 || !has(r.Notes, "lease finished") {
			t.Fatalf("claims sent %d; deleted %v; notes %v, warnings %v", len(at), d.deletes(), r.Notes, r.Warnings)
		}
		for i := 1; i < len(at); i++ {
			if gap := at[i].Sub(at[i-1]); gap < 150*time.Millisecond {
				t.Errorf("claim %d sent %s after the last: no pause", i+1, gap)
			}
		}
	})
}

// TestReapClaimInFlightAtTheDeadline (item 1): a claim still in flight when
// its share of the budget ends is waited for one reserve more; one that
// answers then, or applied and never answers, is given back within the
// budget. One that has not applied by then is a warning.
func TestReapClaimInFlightAtTheDeadline(t *testing.T) {
	const budget = 2 * time.Second // a 500 ms reserve
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	cases := []struct {
		name   string
		a      *answers
		lease  bool // whether the claim applied
		say    string
		warned bool
	}{
		{"applied, answered late", &answers{after: func(actx context.Context, err error) error {
			<-actx.Done()
			time.Sleep(50 * time.Millisecond)
			return err
		}}, true, "lease suspended: the claim answered too late to go on", true},
		{"applied, never answered", &answers{after: func(context.Context, error) error {
			<-release
			return errors.New("released")
		}}, true, "lease suspended: the claim's answer was lost", true},
		{"not applied, never answered", &answers{before: func(context.Context) error {
			<-release
			return errors.New("released")
		}}, false, "the claim has not applied yet", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			w.stale()
			before := w.raw(west, west)
			d := newReaper(w)
			start := time.Now()
			r := lastmile.Run(ctx, w.opts(reap(d), func(o *lastmile.Options) {
				o.Budget = budget
				o.Lifecycle = w.cli(west, c.a)
			}))
			if el := time.Since(start); el > budget+300*time.Millisecond {
				t.Errorf("Run took %s with a %s budget", el, budget)
			}
			if len(d.deletes()) != 0 || !has(append(r.Notes, r.Warnings...), c.say) {
				t.Errorf("deleted %v; notes %v, warnings %v", d.deletes(), r.Notes, r.Warnings)
			}
			it, _ := w.item(west)
			if c.lease {
				if it.Lease != nil || it.State != lifecycle.StateIdle || !it.Incomplete {
					t.Errorf("item %+v; want the claim given back (suspended)", it)
				}
				w.creatorDoesNotWait(west)
			} else if !reflect.DeepEqual(w.raw(west, west), before) {
				t.Errorf("item %+v; want it as it was", it)
			}
		})
	}
}

// TestReapRoomRightBeforeTheClaim (item 2): the budget is checked again after
// the probes, for the claim and two reserves more: two 800 ms CanDelete
// probes in a 2 s budget leave too little, and so do two 700 ms ones in 4 s
// (2.6 s left: two reserves, not three), and nothing is claimed.
func TestReapRoomRightBeforeTheClaim(t *testing.T) {
	for _, c := range []struct {
		budget, probe time.Duration
		needs         string
	}{
		{2 * time.Second, 800 * time.Millisecond, "1.5s"},
		{4 * time.Second, 700 * time.Millisecond, "3s"},
	} {
		t.Run(c.budget.String(), func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			w.stale()
			before := w.raw(west, west)
			d := newReaper(w)
			d.can = func(footprint.Resource) error { time.Sleep(c.probe); return nil }
			r := lastmile.Run(ctx, w.opts(reap(d), func(o *lastmile.Options) { o.Budget = c.budget }))
			if len(d.probes()) != 2 {
				t.Fatalf("probed %v", d.probes())
			}
			if !reflect.DeepEqual(w.raw(west, west), before) || len(d.deletes()) != 0 {
				t.Fatalf("claimed with too little budget left: deleted %v; notes %v", d.deletes(), r.Notes)
			}
			if !hasAction(r.WouldDo, lastmile.KindResumeTeardown, "of the budget left, under the "+c.needs+" a claim needs") {
				t.Errorf("would %v; notes %v, warnings %v", r.WouldDo, r.Notes, r.Warnings)
			}
		})
	}
}

// TestReapResidueRoomAfterTheFence (item 2): the claim checks the budget a
// last time, after the residue's fence: a fence write that took the room
// leaves nothing claimed, and the fence removed.
func TestReapResidueRoomAfterTheFence(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.report.Resources = append(w.report.Resources, invokeRole())
	if err := w.backend.MarkActive(ctx, tags.ToolSpawn, east); err != nil {
		t.Fatal(err)
	}
	d := newReaper(w)
	w.fakes[east].Err = func(op string, in any) error {
		if op == "TransactWriteItems" && writeKind(op, in) != "probe" {
			time.Sleep(900 * time.Millisecond) // the fence: SetIdleIfUnchanged
		}
		return nil
	}
	r := lastmile.Run(ctx, w.opts(reap(d), func(o *lastmile.Options) {
		o.Budget = 2 * time.Second
		o.Residue = []footprint.Resource{invokeRole()}
	}))
	if _, ok := w.item(lifecycle.ScopeGlobal); ok || len(d.deletes()) != 0 {
		t.Errorf("global item left %v, deleted %v", ok, d.deletes())
	}
	if !has(r.Notes, "global: not claimed: only ") || !has(r.Notes, "is removed") {
		t.Errorf("notes %v, warnings %v", r.Notes, r.Warnings)
	}
}

// lastWrite records when each region's last lifecycle write (not a probe)
// was sent.
func lastWrite(w *world, regions ...string) func() time.Time {
	var mu sync.Mutex
	var last time.Time
	for _, region := range regions {
		prev := w.fakes[region].Err
		w.fakes[region].Err = func(op string, in any) error {
			if isWrite(op) && writeKind(op, in) != "probe" {
				mu.Lock()
				last = time.Now()
				mu.Unlock()
			}
			if prev != nil {
				return prev(op, in)
			}
			return nil
		}
	}
	return func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return last
	}
}

// TestReapLeaseEndKeepsItsReserve (item 3): the deletes and every read under
// the lease end a reserve before the budget, so the lease's end is sent with
// its reserve still ahead of it, wherever the budget ran out.
func TestReapLeaseEndKeepsItsReserve(t *testing.T) {
	const budget = 2 * time.Second // a 500 ms reserve
	check := func(t *testing.T, start time.Time, last func() time.Time) {
		t.Helper()
		if at := last().Sub(start); at <= 0 || at > budget-250*time.Millisecond {
			t.Errorf("the lease's end was sent %s into a %s budget: less than half its %s reserve left", at, budget, budget/4)
		}
	}
	t.Run("the deletes run out", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		w.stale()
		d := newReaper(w)
		d.del = func(dctx context.Context, _ footprint.Resource) error { <-dctx.Done(); return dctx.Err() }
		last := lastWrite(w, west)
		start := time.Now()
		r := lastmile.Run(ctx, w.opts(reap(d), func(o *lastmile.Options) { o.Budget = budget }))
		check(t, start, last)
		if it, _ := w.item(west); it.Lease != nil || !has(r.Notes, "lease suspended") {
			t.Errorf("item %+v; notes %v, warnings %v", it, r.Notes, r.Warnings)
		}
	})
	t.Run("the activity read under the lease runs out", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		w.stale()
		d := newReaper(w)
		var mu sync.Mutex
		reads := 0
		last := lastWrite(w, west)
		start := time.Now()
		r := lastmile.Run(ctx, w.opts(reap(d), func(o *lastmile.Options) {
			o.Budget, o.FullVisibility = budget, true
			o.Activity = func(actx context.Context, sc string) (bool, error) {
				if sc != west {
					return true, nil
				}
				mu.Lock()
				reads++
				n := reads
				mu.Unlock()
				if n == 1 {
					return false, nil
				}
				<-actx.Done()
				return false, actx.Err()
			}
		}))
		check(t, start, last)
		if it, _ := w.item(west); it.Lease != nil || len(d.deletes()) != 0 || !has(r.Notes, "lease suspended: the activity could not be read") {
			t.Errorf("item %+v; deleted %v; notes %v, warnings %v", it, d.deletes(), r.Notes, r.Warnings)
		}
	})
	t.Run("the residue's reads under the lease run out", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		w.report.Resources = append(w.report.Resources, invokeRole())
		if err := w.backend.MarkActive(ctx, tags.ToolSpawn, east); err != nil {
			t.Fatal(err)
		}
		d := newReaper(w)
		var mu sync.Mutex
		armed := false
		w.fakes[west].Hook = func(hctx context.Context, op string) {
			mu.Lock()
			a := armed
			mu.Unlock()
			if a && op == "GetItem" {
				<-hctx.Done()
			}
		}
		last := lastWrite(w, east)
		prev := w.fakes[east].Err
		w.fakes[east].Err = func(op string, in any) error {
			if writeKind(op, in) == "claim" {
				mu.Lock()
				armed = true
				mu.Unlock()
			}
			return prev(op, in)
		}
		start := time.Now()
		r := lastmile.Run(ctx, w.opts(reap(d), func(o *lastmile.Options) {
			o.Budget = budget
			o.Residue = []footprint.Resource{invokeRole()}
		}))
		check(t, start, last)
		if _, ok := w.item(lifecycle.ScopeGlobal); ok || len(d.deletes()) != 0 || !has(r.Notes, "lease finished: the residue is needed again") {
			t.Errorf("global item %v; deleted %v; notes %v, warnings %v", ok, d.deletes(), r.Notes, r.Warnings)
		}
	})
}

// TestReapIdleClaimKeepsTheGrace (item 7, mutant M7): the idle teardown's
// claim carries the grace itself, so an item idle again since it was judged
// (its idleSince moved to now) is not claimed.
func TestReapIdleClaimKeepsTheGrace(t *testing.T) {
	w, d, opts := spawnIdleDue(t)
	key := lifecycle.ItemKey(tags.ToolSpawn, west)
	var once sync.Once
	d.can = func(footprint.Resource) error {
		once.Do(func() {
			f := w.fakes[west]
			raw := f.Item(lifecycle.TableName, key)
			raw["idleSince"] = &types.AttributeValueMemberS{Value: w.clock().UTC().Format("2006-01-02T15:04:05.000Z")}
			if err := f.PutRaw(lifecycle.TableName, raw); err != nil {
				t.Error(err)
			}
		})
		return nil
	}
	r := lastmile.Run(ctx, opts())
	it, _, _ := w.backend.Get(ctx, tags.ToolSpawn, west)
	if len(d.deletes()) != 0 || it.Lease != nil || it.State != lifecycle.StateIdle {
		t.Fatalf("deleted %v, item %+v", d.deletes(), it)
	}
	if !has(r.Notes, key+": not claimed: ") || !has(r.Notes, "idle for 0s of 24h0m0s") {
		t.Errorf("notes %v, warnings %v", r.Notes, r.Warnings)
	}
}

// TestReapResumesAStaleLock: an IDLE item whose lease's holder died (a lock
// by a client older than the lease kind, which reads as a lease) is resumed
// with the grace again (the claim carries it): past the grace it is torn
// down; within it, not claimed.
func TestReapResumesAStaleLock(t *testing.T) {
	for name, c := range map[string]struct {
		idle   time.Duration
		claims bool
	}{
		"past the grace": {grace + time.Hour, true},
		"within it":      {time.Hour, false},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			if err := w.backend.MarkActive(ctx, tool, west); err != nil {
				t.Fatal(err)
			}
			w.advance(lifecycle.DefaultMarkBound + time.Minute)
			if _, _, err := w.backend.Observe(ctx, tool, west, false); err != nil {
				t.Fatal(err)
			}
			w.advance(c.idle)
			it, ok := w.item(west)
			if _, err := w.backend.LockIfUnchanged(ctx, tool, west, lifecycle.ExpectOf(it, ok)); err != nil {
				t.Fatal(err)
			}
			raw := w.raw(west, west)
			lease := raw["lease"].(*types.AttributeValueMemberM)
			delete(lease.Value, "kind") // an older client's lock
			if err := w.fakes[west].PutRaw(lifecycle.TableName, raw); err != nil {
				t.Fatal(err)
			}
			w.advance(lifecycle.DefaultStaleAfter + time.Minute)
			d := newReaper(w)
			r := lastmile.Run(ctx, w.opts(reap(d)))
			_, left := w.item(west)
			if c.claims && (left || len(d.deletes()) != 2) {
				t.Errorf("item left %v, deleted %v; notes %v, warnings %v", left, d.deletes(), r.Notes, r.Warnings)
			}
			if !c.claims && (!left || len(d.deletes()) != 0 || !has(r.Notes, "not claimed: ") || !has(r.Notes, " of 24h0m0s")) {
				t.Errorf("item left %v, deleted %v; notes %v, warnings %v", left, d.deletes(), r.Notes, r.Warnings)
			}
		})
	}
}

// TestReapClaimFailures: the claim's other answers. A panic is an error, a
// validation error is not tried again, a throttle that outlasts the claim's
// share of the budget stops, and a lost answer whose lease cannot be looked
// for is a warning (for the residue, that its fence may be left).
func TestReapClaimFailures(t *testing.T) {
	key := lifecycle.ItemKey(tool, west)
	t.Run("a panic in the claim", func(t *testing.T) {
		w := newWorld(t)
		w.stale()
		before := w.raw(west, west)
		r := lastmile.Run(ctx, w.opts(reap(newReaper(w)), func(o *lastmile.Options) {
			o.Lifecycle = w.cli(west, &answers{before: func(context.Context) error { panic("boom") }})
		}))
		if !has(r.Warnings, key+": claim: panic: boom") || !reflect.DeepEqual(w.raw(west, west), before) {
			t.Errorf("warnings %v", r.Warnings)
		}
	})
	t.Run("a validation error is not tried again", func(t *testing.T) {
		w := newWorld(t)
		w.stale()
		var mu sync.Mutex
		sent := 0
		r := lastmile.Run(ctx, w.opts(reap(newReaper(w)), func(o *lastmile.Options) {
			o.Lifecycle = w.cli(west, &answers{before: func(context.Context) error {
				mu.Lock()
				defer mu.Unlock()
				sent++
				return ddbErr("ValidationException")
			}})
		}))
		if sent != 1 || !has(r.Warnings, key+": claim: ") {
			t.Errorf("sent %d; warnings %v", sent, r.Warnings)
		}
	})
	t.Run("a throttle that outlasts the claim's share", func(t *testing.T) {
		w := newWorld(t)
		w.stale()
		before := w.raw(west, west)
		start := time.Now()
		r := lastmile.Run(ctx, w.opts(reap(newReaper(w)), func(o *lastmile.Options) {
			o.Budget = time.Second // a 250 ms reserve: the claim's share ends at 500 ms
			o.Lifecycle = w.cli(west, &answers{before: func(context.Context) error {
				time.Sleep(300 * time.Millisecond)
				return throttled
			}})
		}))
		if el := time.Since(start); el > 1200*time.Millisecond {
			t.Errorf("Run took %s with a 1 s budget", el)
		}
		if !has(r.Warnings, key+": claim: ") || !reflect.DeepEqual(w.raw(west, west), before) {
			t.Errorf("warnings %v", r.Warnings)
		}
	})
	// lostAndUnreadable answers the claim as lost after it applied, and
	// fails every read of region after that.
	lostAndUnreadable := func(w *world, region string) *answers {
		var mu sync.Mutex
		armed := false
		w.fakes[region].Err = func(op string, _ any) error {
			mu.Lock()
			defer mu.Unlock()
			if armed && op == "GetItem" {
				return throttled
			}
			return nil
		}
		return &answers{after: func(_ context.Context, err error) error {
			mu.Lock()
			armed = true
			mu.Unlock()
			return errors.New("connection reset")
		}}
	}
	t.Run("a lost answer whose lease cannot be looked for", func(t *testing.T) {
		w := newWorld(t)
		w.stale()
		r := lastmile.Run(ctx, w.opts(reap(newReaper(w)), func(o *lastmile.Options) {
			o.Lifecycle = w.cli(west, lostAndUnreadable(w, west))
		}))
		if !has(r.Warnings, key+": cannot tell whether the claim applied") || !has(r.Warnings, "stays held until it goes stale (20m0s)") {
			t.Errorf("warnings %v", r.Warnings)
		}
	})
	t.Run("the residue's: its fence may be left", func(t *testing.T) {
		w := newWorld(t)
		w.report.Resources = append(w.report.Resources, invokeRole())
		if err := w.backend.MarkActive(ctx, tags.ToolSpawn, east); err != nil {
			t.Fatal(err)
		}
		d := newReaper(w)
		r := lastmile.Run(ctx, w.opts(reap(d), func(o *lastmile.Options) {
			o.Residue = []footprint.Resource{invokeRole()}
			o.Lifecycle = w.cli(east, lostAndUnreadable(w, east))
		}))
		if !has(r.Warnings, "recorded IDLE to fence the residue, may be left") || len(d.deletes()) != 0 {
			t.Errorf("warnings %v, deleted %v", r.Warnings, d.deletes())
		}
	})
}
