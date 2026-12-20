package lifecycle_test

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"github.com/spore-host/libs/lifecycle"
)

// Mixed fleets (libs#96): clients of libs v0.55.0, v0.56.0 and v0.57.0 share
// a table with this one. The older clients' writes are below, as those
// releases sent them.

func nAttr(v int64) types.AttributeValue {
	return &types.AttributeValueMemberN{Value: strconv.FormatInt(v, 10)}
}

// update runs one UpdateItem on the region's item, as another client would.
func (e *env) update(t *testing.T, upd, cond string, nm map[string]string, vals map[string]types.AttributeValue) error {
	t.Helper()
	in := &dynamodb.UpdateItemInput{
		TableName:                 aws.String(lifecycle.TableName),
		Key:                       map[string]types.AttributeValue{"pk": sAttr(lifecycle.ItemKey(tool, region))},
		UpdateExpression:          aws.String(upd),
		ExpressionAttributeNames:  nm,
		ExpressionAttributeValues: vals,
	}
	if cond != "" {
		in.ConditionExpression = aws.String(cond)
	}
	_, err := e.fake().UpdateItem(context.Background(), in)
	return err
}

// v055MarkActive is a libs v0.55.0 MarkActive: ACTIVE and epoch+1, with no
// time at all and no stamp, removing idleSince and a stale lease.
func (e *env) v055MarkActive(t *testing.T) {
	t.Helper()
	err := e.update(t, "SET #state = :active, #epoch = if_not_exists(#epoch, :zero) + :one, #tool = :tool, #scope = :scope REMOVE #idleSince, #lease",
		"(attribute_not_exists(#lease) OR #lease.#heartbeat < :stale)",
		map[string]string{"#state": "state", "#epoch": "epoch", "#tool": "tool", "#scope": "scope", "#idleSince": "idleSince", "#lease": "lease", "#heartbeat": "heartbeat"},
		map[string]types.AttributeValue{":active": sAttr("ACTIVE"), ":zero": nAttr(0), ":one": nAttr(1), ":tool": sAttr(string(tool)),
			":scope": sAttr(region), ":stale": sAttr(ts(e.clock().Add(-lifecycle.DefaultStaleAfter)))})
	if err != nil {
		t.Fatal(err)
	}
}

// v055IdleObserve is a libs v0.55.0 idle Observe: IDLE, idleSince if not
// set, no stamp; it knows no marks, so it leaves them.
func (e *env) v055IdleObserve(t *testing.T) {
	t.Helper()
	it := e.item(t)
	vals := map[string]types.AttributeValue{":idle": sAttr("IDLE"), ":now": sAttr(ts(e.clock())), ":tool": sAttr(string(tool)), ":scope": sAttr(region),
		":stale": sAttr(ts(e.clock().Add(-lifecycle.DefaultStaleAfter))), ":epoch": nAttr(it.Epoch)}
	err := e.update(t, "SET #state = :idle, #idleSince = if_not_exists(#idleSince, :now), #tool = :tool, #scope = :scope REMOVE #lease",
		"#epoch = :epoch AND attribute_not_exists(#holds) AND (attribute_not_exists(#lease) OR #lease.#heartbeat < :stale)",
		map[string]string{"#state": "state", "#idleSince": "idleSince", "#tool": "tool", "#scope": "scope", "#lease": "lease", "#epoch": "epoch",
			"#holds": "holds", "#heartbeat": "heartbeat"}, vals)
	if err != nil {
		t.Fatal(err)
	}
}

// v057IdleObserve is a libs v0.56.0 or v0.57.0 idle Observe's write (they
// are the same): IDLE, idleSince if not set, the state and epoch stamped,
// marks and a stale lease removed, conditional on the epoch and
// lastActivityAt it read; it sets no lastActivityAt.
func (e *env) v057IdleObserve(t *testing.T) {
	t.Helper()
	it := e.item(t)
	nm := map[string]string{"#state": "state", "#idleSince": "idleSince", "#tool": "tool", "#scope": "scope", "#lease": "lease", "#epoch": "epoch",
		"#holds": "holds", "#heartbeat": "heartbeat", "#marks": "marks", "#stampState": "stampState", "#stampEpoch": "stampEpoch",
		"#lastActivityAt": "lastActivityAt"}
	vals := map[string]types.AttributeValue{":idle": sAttr("IDLE"), ":now": sAttr(ts(e.clock())), ":tool": sAttr(string(tool)), ":scope": sAttr(region),
		":stale": sAttr(ts(e.clock().Add(-lifecycle.DefaultStaleAfter))), ":stampState": sAttr("IDLE"), ":szero": nAttr(0)}
	cond := "attribute_not_exists(#epoch)"
	if it.Epoch != 0 {
		cond, vals[":epoch"] = "#epoch = :epoch", nAttr(it.Epoch)
	}
	if it.LastActivityAt.IsZero() {
		cond += " AND attribute_not_exists(#lastActivityAt)"
	} else {
		cond += " AND #lastActivityAt = :xlast"
		vals[":xlast"] = sAttr(ts(it.LastActivityAt))
	}
	err := e.update(t, "SET #state = :idle, #idleSince = if_not_exists(#idleSince, :now), #tool = :tool, #scope = :scope, "+
		"#stampState = :stampState, #stampEpoch = if_not_exists(#epoch, :szero) REMOVE #lease, #marks",
		cond+" AND attribute_not_exists(#holds) AND (attribute_not_exists(#lease) OR NOT (#lease.#heartbeat >= :stale))", nm, vals)
	if err != nil {
		t.Fatal(err)
	}
}

// v057IdleSince is libs v0.56.0's and v0.57.0's IdleSince (InUse is
// unchanged): what a reader that has not taken this fix judges.
func v057IdleSince(it lifecycle.Item, now time.Time) time.Time {
	if lifecycle.InUse(it, now, bound) {
		return time.Time{}
	}
	latest := it.LastActivityAt
	later := func(t time.Time) {
		if t.After(latest) {
			latest = t
		}
	}
	for _, m := range it.Marks {
		at := m.At
		if at.IsZero() {
			at = it.ActiveAt
		}
		if !at.IsZero() {
			later(at.Add(bound))
		}
	}
	if !it.PulseAt.IsZero() {
		later(it.PulseAt.Add(bound))
	}
	if it.Lease != nil && !it.Lease.Heartbeat.IsZero() {
		later(it.Lease.Heartbeat.Add(lifecycle.DefaultStaleAfter))
	}
	if untimed := it.State != "" && (it.StampState != it.State || it.StampEpoch != it.Epoch); latest.IsZero() || untimed {
		later(it.IdleSince)
	}
	return latest
}

// idleWriter is one way an item is recorded IDLE, by a client of some
// version.
type idleWriter struct {
	name string
	idle func(t *testing.T, e *env)
	// stamps: the write records in lastActivityAt what it ended, so that a
	// reader still on v0.56.0 or v0.57.0 judges it right too.
	stamps bool
}

func idleWriters() []idleWriter {
	return []idleWriter{
		{"a v0.57.0 backstop's idle Observe", func(t *testing.T, e *env) { e.v057IdleObserve(t) }, false},
		{"this package's idle Observe", func(t *testing.T, e *env) {
			t.Helper()
			if _, _, err := e.c.Observe(context.Background(), tool, region, false); err != nil {
				t.Fatal(err)
			}
		}, true},
		// The write a reader that judged the item makes before it claims
		// (lagotto's account-wide actor and `lagotto teardown`), here past
		// what InUse says, as `lagotto teardown` does over an older
		// lagotto's ACTIVE.
		{"SetIdleIfUnchanged as judged", func(t *testing.T, e *env) {
			t.Helper()
			it, ok := e.read(region)
			if _, err := e.c.SetIdleIfUnchanged(context.Background(), tool, region, lifecycle.ExpectOf(it, ok)); err != nil {
				t.Fatal(err)
			}
		}, false},
	}
}

// TestMixedFleetOlderMarkThenIdle (libs#96, 1): a v0.55.0 creator marks an
// item a newer one stamped; minutes later an idle write records it IDLE. The
// reader's IdleSince is never before that mark, so the documented pattern
// (IdleSince, then ClaimIfUnchanged with grace 0 on exactly the item judged)
// does not claim a scope an older creator marked minutes ago.
func TestMixedFleetOlderMarkThenIdle(t *testing.T) {
	ctx := context.Background()
	for _, w := range idleWriters() {
		t.Run(w.name, func(t *testing.T) {
			e := newEnv(t)
			// A newer creator's run, long over: the item is stamped, its
			// last activity t0.
			tok, err := e.c.Mark(ctx, tool, region)
			if err != nil {
				t.Fatal(err)
			}
			if done, err := e.c.MarkDone(ctx, tool, region, tok); !done || err != nil {
				t.Fatalf("MarkDone: %v %v", done, err)
			}
			e.advance(grace + 6*time.Hour)

			// An older creator marks it: no time recorded, in use.
			marked := e.clock()
			e.v055MarkActive(t)
			if it, _ := e.read(region); !lifecycle.InUse(it, e.clock(), bound) {
				t.Fatalf("an older creator's ACTIVE is not in use: %+v", it)
			}

			// Minutes later it is recorded idle.
			e.advance(5 * time.Minute)
			recorded := e.clock()
			w.idle(t, e)
			e.advance(time.Minute)

			judged, ok := e.read(region)
			if judged.State != lifecycle.StateIdle || lifecycle.InUse(judged, e.clock(), bound) {
				t.Fatalf("not recorded idle, or still in use (an older reader's InUse is this one): %+v", judged)
			}
			since := e.c.IdleSince(judged, bound)
			if since.Before(marked) || !since.Equal(recorded) {
				t.Errorf("IdleSince = %v: before the older creator's mark at %v (want %v, when it was recorded idle)", since, marked, recorded)
			}
			if e.clock().Sub(since) >= grace {
				if _, err := e.c.ClaimIfUnchanged(ctx, tool, region, 0, lifecycle.ExpectOf(judged, ok)); err == nil {
					t.Fatalf("claimed %s after an older creator marked it", e.clock().Sub(marked))
				}
			}
			if old := v057IdleSince(judged, e.clock()); w.stamps && old.Before(marked) {
				t.Errorf("a v0.57.0 reader's IdleSince = %v, before the older creator's mark at %v", old, marked)
			}
			// The claim's own condition, with the grace (spawn's pattern),
			// refuses it whoever wrote the idle: every activation, of every
			// version, removes idleSince.
			if _, err := e.c.ClaimIfUnchanged(ctx, tool, region, grace, lifecycle.ExpectOf(judged, ok)); !errors.Is(err, lifecycle.ErrNotClaimable) {
				t.Errorf("ClaimIfUnchanged with the grace: %v", err)
			}

			// A grace after it was recorded, it is due, and claimed.
			e.advance(grace)
			judged, ok = e.read(region)
			if got := e.clock().Sub(e.c.IdleSince(judged, bound)); got < grace {
				t.Errorf("a grace after: idle for %s", got)
			}
			if _, err := e.c.ClaimIfUnchanged(ctx, tool, region, 0, lifecycle.ExpectOf(judged, ok)); err != nil {
				t.Errorf("a grace after: %v", err)
			}
		})
	}
}

// TestMixedFleetDeadMarkIdleSinceNeverMovesBack (libs#96, 2): an idle write
// that removes a creator's dead mark leaves IdleSince where it was or later,
// for the bound it was judged with and for a longer one that still counted
// the mark live.
func TestMixedFleetDeadMarkIdleSinceNeverMovesBack(t *testing.T) {
	ctx := context.Background()
	for _, w := range idleWriters() {
		t.Run(w.name, func(t *testing.T) {
			e := newEnv(t)
			if _, err := e.c.Mark(ctx, tool, region); err != nil { // a creator that then died
				t.Fatal(err)
			}
			e.advance(bound + 10*time.Minute)
			before, _ := e.read(region)
			judged := e.c.IdleSince(before, bound)
			if lifecycle.InUse(before, e.clock(), bound) || !judged.Equal(t0.Add(bound)) {
				t.Fatalf("before: in use, or idle since %v", judged)
			}
			if !lifecycle.InUse(before, e.clock(), 2*bound) {
				t.Fatal("a reader with twice the bound counts the mark live")
			}
			recorded := e.clock()

			w.idle(t, e)
			after, _ := e.read(region)
			if len(after.Marks) != 0 || after.State != lifecycle.StateIdle {
				t.Fatalf("the dead mark is still there: %+v", after)
			}
			for _, at := range []time.Duration{0, time.Hour, grace} {
				now := recorded.Add(at)
				if got := lifecycle.IdleSince(after, now, bound); got.Before(judged) {
					t.Errorf("+%s: IdleSince = %v, before %v as judged before the write", at, got, judged)
				}
				if got := lifecycle.IdleSince(after, now, 2*bound); got.Before(recorded) {
					t.Errorf("+%s: with twice the bound, idle since %v, before %v, when it was last in use", at, got, recorded)
				}
				if old := v057IdleSince(after, now); w.stamps && old.Before(judged) {
					t.Errorf("+%s: a v0.57.0 reader's IdleSince = %v, before %v", at, old, judged)
				}
			}
		})
	}
}

// race makes between run between a write's read and the write, op.
func (e *env) race(t *testing.T, op string, between func()) {
	f := e.fake()
	f.Err = func(o string, _ any) error {
		if o == op {
			f.Err = nil
			between()
		}
		return nil
	}
	t.Cleanup(func() { f.Err = nil })
}

// refresh is a RefreshMark's write of tok whose lastActivityAt stamp falls in
// the millisecond the caller judged, so the lastActivityAt pin cannot see it.
func (e *env) refresh(t *testing.T, tok string) func() {
	return func() {
		if err := e.update(t, "SET #marks.#tok = :now", "", map[string]string{"#marks": "marks", "#tok": tok},
			map[string]types.AttributeValue{":now": sAttr(ts(e.clock()))}); err != nil {
			t.Error(err)
		}
	}
}

// TestIdleWritesRaceARefresh: an idle Observe or SetIdleIfUnchanged that
// would remove a mark judged dead checks, in its write, that it still is: a
// refresh the lastActivityAt pin cannot see leaves the creator's mark, and
// so the next claim sees it.
func TestIdleWritesRaceARefresh(t *testing.T) {
	ctx := context.Background()
	for _, how := range []string{"Observe", "SetIdleIfUnchanged"} {
		t.Run(how, func(t *testing.T) {
			e := newEnv(t)
			tok, err := e.c.Mark(ctx, tool, region)
			if err != nil {
				t.Fatal(err)
			}
			e.advance(bound + time.Minute)
			judged, ok := e.read(region)
			e.race(t, "TransactWriteItems", e.refresh(t, tok))
			if how == "Observe" {
				if _, _, err := e.c.Observe(ctx, tool, region, false); err != nil {
					t.Fatal(err)
				}
			} else if _, err := e.c.SetIdleIfUnchanged(ctx, tool, region, lifecycle.ExpectOf(judged, ok)); !errors.Is(err, lifecycle.ErrInUse) {
				t.Errorf("SetIdleIfUnchanged: %v, want ErrInUse", err)
			}
			if it, _ := e.read(region); len(it.Marks) != 1 || it.State != lifecycle.StateActive || !lifecycle.InUse(it, e.clock(), bound) {
				t.Errorf("the refreshed mark: %+v", it)
			}
		})
	}
}

// TestClaimRacesAnUnstampingCreator (libs#96, 5): a creator that marks after
// the claim's judgment, between its read and its write, refuses the claim in
// the write's condition, even one that stamps nothing (libs v0.55.0, whose
// activation bumps the epoch: the Expect pins it), and even after a v0.57.0
// backstop recorded the item idle again. A stamped creator's refresh, or a
// pulse, that the lastActivityAt pin cannot see (two writes in one
// millisecond) refuses it too: the condition checks the judged marks and the
// pulse themselves.
func TestClaimRacesAnUnstampingCreator(t *testing.T) {
	ctx := context.Background()
	idleDue := func(t *testing.T) *env {
		e := newEnv(t)
		if err := e.c.MarkActive(ctx, tool, region); err != nil {
			t.Fatal(err)
		}
		if _, _, err := e.c.Observe(ctx, tool, region, false); err != nil {
			t.Fatal(err)
		}
		e.advance(grace + time.Hour)
		return e
	}
	// withDeadMark is an IDLE item due for a claim, with a mark older than
	// the bound on it (one an older backstop's idle Observe left).
	withDeadMark := func(t *testing.T) (*env, string) {
		e := newEnv(t)
		tok, err := e.c.Mark(ctx, tool, region)
		if err != nil {
			t.Fatal(err)
		}
		e.advance(bound + time.Minute)
		e.v055IdleObserve(t)
		e.advance(grace)
		return e, tok
	}
	pulse := func(e *env) func() {
		return func() {
			if err := e.update(t, "SET #pulseAt = :now", "", map[string]string{"#pulseAt": "pulseAt"},
				map[string]types.AttributeValue{":now": sAttr(ts(e.clock()))}); err != nil {
				t.Error(err)
			}
		}
	}
	cases := []struct {
		name  string
		setup func(t *testing.T) (*env, func(e *env) func())
		claim string // "ClaimIfUnchanged" or "Claim"
	}{
		{"a v0.55.0 MarkActive", func(t *testing.T) (*env, func(*env) func()) {
			return idleDue(t), func(e *env) func() { return func() { e.v055MarkActive(t) } }
		}, "ClaimIfUnchanged"},
		{"a v0.55.0 MarkActive, then a v0.57.0 idle Observe", func(t *testing.T) (*env, func(*env) func()) {
			return idleDue(t), func(e *env) func() {
				return func() {
					e.v055MarkActive(t)
					e.advance(time.Minute)
					e.v057IdleObserve(t)
				}
			}
		}, "ClaimIfUnchanged"},
		{"a refresh in the judged millisecond", func(t *testing.T) (*env, func(*env) func()) {
			e, tok := withDeadMark(t)
			return e, func(e *env) func() { return e.refresh(t, tok) }
		}, "ClaimIfUnchanged"},
		{"a refresh in the judged millisecond, Claim", func(t *testing.T) (*env, func(*env) func()) {
			e, tok := withDeadMark(t)
			return e, func(e *env) func() { return e.refresh(t, tok) }
		}, "Claim"},
		{"a pulse the epoch did not record", func(t *testing.T) (*env, func(*env) func()) {
			return idleDue(t), pulse
		}, "ClaimIfUnchanged"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e, race := c.setup(t)
			judged, ok := e.read(region)
			if lifecycle.InUse(judged, e.clock(), bound) || e.clock().Sub(e.c.IdleSince(judged, bound)) < grace {
				t.Fatalf("not judged due: %+v", judged)
			}
			e.race(t, "UpdateItem", race(e))
			var err error
			if c.claim == "Claim" {
				_, err = e.c.Claim(ctx, tool, region, grace)
			} else {
				_, err = e.c.ClaimIfUnchanged(ctx, tool, region, 0, lifecycle.ExpectOf(judged, ok))
			}
			var nc *lifecycle.NotClaimableError
			if !errors.As(err, &nc) || nc.Reason != "changed while claiming" || !nc.Sent {
				t.Errorf("%s: %v (sent %v), want refused in its write, marked sent", c.claim, err, nc != nil && nc.Sent)
			}
			if it, _ := e.read(region); it.Lease != nil {
				t.Errorf("a lease was taken: %+v", it.Lease)
			}
		})
	}
}

// TestClaimIfUnchangedRefusesALivePulse: an item judged with a MarkActive
// younger than the bound on it is in use (InUse), and ClaimIfUnchanged
// refuses it on its read, as SetIdleIfUnchanged does.
func TestClaimIfUnchangedRefusesALivePulse(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	if err := e.c.MarkActive(ctx, tool, region); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.c.Observe(ctx, tool, region, false); err != nil { // a backstop that sees no resources yet
		t.Fatal(err)
	}
	it, ok := e.read(region)
	var nc *lifecycle.NotClaimableError
	if _, err := e.c.ClaimIfUnchanged(ctx, tool, region, 0, lifecycle.ExpectOf(it, ok)); !errors.As(err, &nc) || nc.Reason != "a creator marked it active within the mark bound" {
		t.Errorf("a live pulse: %v", err)
	}
	e.advance(bound)
	if _, err := e.c.ClaimIfUnchanged(ctx, tool, region, 0, lifecycle.ExpectOf(it, ok)); err != nil {
		t.Errorf("past the bound: %v", err)
	}
}

// TestObserveStampsWhatItEnds: an idle Observe that ends what no time on the
// item records stamps lastActivityAt with when that ended: now, for an older
// client's ACTIVE or a dead mark; the stored idleSince, for an older client's
// TEARDOWN (so its teardown resumes at once, as its claimant judged); and
// nothing otherwise. Its condition is still the lastActivityAt it read.
func TestObserveStampsWhatItEnds(t *testing.T) {
	ctx := context.Background()
	t.Run("nothing to record", func(t *testing.T) {
		e := newEnv(t)
		tok, _ := e.c.Mark(ctx, tool, region)
		if done, _ := e.c.MarkDone(ctx, tool, region, tok); !done {
			t.Fatal("done")
		}
		e.advance(time.Hour)
		if it, _, err := e.c.Observe(ctx, tool, region, false); err != nil || !it.LastActivityAt.Equal(t0) {
			t.Errorf("lastActivityAt = %v, want the done's %v (%v)", it.LastActivityAt, t0, err)
		}
	})
	t.Run("an older client's TEARDOWN, its holder gone", func(t *testing.T) {
		e := newEnv(t)
		if err := e.c.MarkActive(ctx, tool, region); err != nil {
			t.Fatal(err)
		}
		e.advance(2 * bound)
		e.v055IdleObserve(t)
		idleAt := e.clock()
		e.advance(grace)
		// libs v0.55.0's Claim: TEARDOWN and its lease, no stamp.
		if err := e.update(t, "SET #state = :teardown, #lease = :lease", "", map[string]string{"#state": "state", "#lease": "lease"},
			map[string]types.AttributeValue{":teardown": sAttr("TEARDOWN"), ":lease": &types.AttributeValueMemberM{Value: map[string]types.AttributeValue{
				"token": sAttr("old"), "owner": sAttr("old backstop"), "heartbeat": sAttr(ts(e.clock())), "step": sAttr("")}}}); err != nil {
			t.Fatal(err)
		}
		e.advance(lifecycle.DefaultStaleAfter + time.Minute)
		it, _, err := e.c.Observe(ctx, tool, region, false)
		if err != nil || it.State != lifecycle.StateIdle || !it.LastActivityAt.Equal(idleAt) || !it.IdleSince.Equal(idleAt) {
			t.Fatalf("after the idle Observe: %+v %v", it, err)
		}
		if got := v057IdleSince(it, e.clock()); !got.Equal(idleAt) {
			t.Errorf("a v0.57.0 reader: idle since %v, want %v", got, idleAt)
		}
		if l, err := e.c.Claim(ctx, tool, region, grace); err != nil {
			t.Errorf("resumed at once: %v", err)
		} else if err := l.Release(ctx); err != nil {
			t.Error(err)
		}
	})
	t.Run("a dead mark, on the condition read", func(t *testing.T) {
		e := newEnv(t)
		tok, _ := e.c.Mark(ctx, tool, region)
		e.advance(bound + time.Minute)
		f := e.fake()
		var cond, xlast string
		f.Err = func(op string, in any) error {
			if tw, ok := in.(*dynamodb.TransactWriteItemsInput); ok && op == "TransactWriteItems" {
				u := tw.TransactItems[1].Update
				cond = aws.ToString(u.ConditionExpression)
				if v, ok := u.ExpressionAttributeValues[":xlast"].(*types.AttributeValueMemberS); ok {
					xlast = v.Value
				}
			}
			return nil
		}
		if _, _, err := e.c.Observe(ctx, tool, region, false); err != nil {
			t.Fatal(err)
		}
		f.Err = nil
		if !strings.Contains(cond, "#lastActivityAt = :xlast") || xlast != ts(t0) {
			t.Errorf("condition %q with :xlast %q: not on the lastActivityAt read (%s)", cond, xlast, ts(t0))
		}
		if it, _ := e.read(region); !it.LastActivityAt.Equal(e.clock()) || len(it.Marks) != 0 {
			t.Errorf("a dead mark removed: %+v, want lastActivityAt %v", it, e.clock())
		}
		if done, err := e.c.MarkDone(ctx, tool, region, tok); done || err != nil {
			t.Errorf("the dead creator's done: %v %v", done, err)
		}
	})
}
