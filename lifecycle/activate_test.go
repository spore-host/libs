package lifecycle_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/smithy-go"

	"github.com/spore-host/libs/lifecycle"
	"github.com/spore-host/libs/tags"
)

// TestActivateIfUnchanged (spore-host/calque#254): a backstop that saw
// activity on an item it read records it only as read. The item goes ACTIVE
// with the grace started over, and nothing else is written. Any change since
// (a live lease above all) refuses it with ErrChanged and writes nothing. It
// never makes the item or the table, and a live closer's sentinel is
// ErrTableClosing.
func TestActivateIfUnchanged(t *testing.T) {
	ctx := context.Background()
	// idle is an item a backstop recorded idle a minute ago, as read now.
	idle := func(e *env) lifecycle.Item {
		t.Helper()
		if err := e.c.MarkActive(ctx, tool, region); err != nil {
			t.Fatal(err)
		}
		if _, _, err := e.c.Observe(ctx, tool, region, false); err != nil {
			t.Fatal(err)
		}
		e.advance(time.Minute)
		it, _ := e.read(region)
		return it
	}
	unchanged := func(t *testing.T, e *env, before lifecycle.Item) {
		t.Helper()
		after, ok := e.read(region)
		if !ok || after.State != before.State || after.Epoch != before.Epoch || !after.IdleSince.Equal(before.IdleSince) ||
			!after.LastActivityAt.Equal(before.LastActivityAt) || lifecycle.ExpectOf(after, ok) != lifecycle.ExpectOf(before, true) {
			t.Errorf("the item changed: %+v, was %+v", after, before)
		}
	}

	t.Run("as read: ACTIVE, the grace started over, nothing else written", func(t *testing.T) {
		e := newEnv(t)
		// A teardown suspended partway: IDLE since t0, incomplete.
		if err := e.idleAndClaim(t).Suspend(ctx); err != nil {
			t.Fatal(err)
		}
		e.advance(time.Hour)
		judged, ok := e.read(region)
		if judged.State != lifecycle.StateIdle || !judged.IdleSince.Equal(t0) || !judged.Incomplete || judged.PulseAt.IsZero() {
			t.Fatalf("set up: %+v", judged)
		}
		now := e.clock()
		if err := e.c.ActivateIfUnchanged(ctx, tool, region, lifecycle.ExpectOf(judged, ok)); err != nil {
			t.Fatal(err)
		}
		it, _ := e.read(region)
		if it.State != lifecycle.StateActive || !it.IdleSince.IsZero() || it.Incomplete || it.Lease != nil || !it.LastActivityAt.Equal(now) {
			t.Errorf("not recorded active now: %+v", it)
		}
		// No pulse, no mark, no epoch: an activation of no creator's. The
		// stamp is this write's, so the item is timed (not an older
		// client's ACTIVE, which InUse holds in use).
		if it.Epoch != judged.Epoch || !it.PulseAt.Equal(judged.PulseAt) || !it.ActiveAt.Equal(judged.ActiveAt) || len(it.Marks) != 0 ||
			it.StampState != lifecycle.StateActive || it.StampEpoch != it.Epoch {
			t.Errorf("more than the activity written: %+v, was %+v", it, judged)
		}
		if lifecycle.InUse(it, e.clock(), bound) || !lifecycle.IdleSince(it, e.clock(), bound).Equal(now) {
			t.Errorf("judged: in use %v, idle since %v, want %v", lifecycle.InUse(it, e.clock(), bound), lifecycle.IdleSince(it, e.clock(), bound), now)
		}
		// The grace counts again from here: an idle record a minute later
		// is claimable only a grace after it.
		e.advance(time.Minute)
		if _, _, err := e.c.Observe(ctx, tool, region, false); err != nil {
			t.Fatal(err)
		}
		e.advance(grace - time.Second)
		if l, err := e.c.Claim(ctx, tool, region, grace); !errors.Is(err, lifecycle.ErrNotClaimable) {
			t.Errorf("claimed within a grace of the activity: %v, %v", l, err)
		}
		e.advance(time.Second)
		if _, err := e.c.Claim(ctx, tool, region, grace); err != nil {
			t.Errorf("a grace after it: %v", err)
		}
	})

	t.Run("its holds and marks stay", func(t *testing.T) {
		e := newEnv(t)
		tok, err := e.client("a creator").Mark(ctx, tool, region)
		if err != nil {
			t.Fatal(err)
		}
		if err := e.c.AddHold(ctx, tool, region, tags.ToolSpawn); err != nil {
			t.Fatal(err)
		}
		e.advance(time.Minute)
		judged, ok := e.read(region)
		if err := e.c.ActivateIfUnchanged(ctx, tool, region, lifecycle.ExpectOf(judged, ok)); err != nil {
			t.Fatal(err)
		}
		if it, _ := e.read(region); it.Epoch != judged.Epoch || len(it.Marks) != 1 || it.Marks[0].Token != tok || len(it.Holds) != 1 {
			t.Errorf("after: %+v, was %+v", it, judged)
		}
	})

	t.Run("a stale lease, as judged, is removed", func(t *testing.T) {
		e := newEnv(t)
		l := e.idleAndClaim(t)
		e.advance(21 * time.Minute)
		judged, ok := e.read(region)
		if err := e.c.ActivateIfUnchanged(ctx, tool, region, lifecycle.ExpectOf(judged, ok)); err != nil {
			t.Fatal(err)
		}
		if it, _ := e.read(region); it.State != lifecycle.StateActive || it.Lease != nil {
			t.Errorf("after: %+v", it)
		}
		if err := l.Step(ctx, "late"); !errors.Is(err, lifecycle.ErrLeaseLost) {
			t.Errorf("its holder's Step = %v, want ErrLeaseLost", err)
		}
	})

	t.Run("a live lease, as judged: refused, its teardown keeps it", func(t *testing.T) {
		e := newEnv(t)
		l := e.idleAndClaim(t)
		held, ok := e.read(region)
		if err := e.c.ActivateIfUnchanged(ctx, tool, region, lifecycle.ExpectOf(held, ok)); !errors.Is(err, lifecycle.ErrChanged) {
			t.Errorf("ActivateIfUnchanged = %v, want ErrChanged", err)
		}
		unchanged(t, e, held)
		if err := l.Step(ctx, "still mine"); err != nil {
			t.Errorf("the teardown lost its lease: %v", err)
		}
	})

	// The calque#254 race: a teardown claims between the backstop's read
	// and its write.
	t.Run("a lease taken since the read: refused, its teardown keeps it", func(t *testing.T) {
		e := newEnv(t)
		e.advance(-grace)
		judged := idle(e)
		e.advance(grace)
		l, err := e.client("calque teardown").Claim(ctx, tool, region, grace)
		if err != nil {
			t.Fatal(err)
		}
		held, _ := e.read(region)
		if err := e.c.ActivateIfUnchanged(ctx, tool, region, lifecycle.ExpectOf(judged, true)); !errors.Is(err, lifecycle.ErrChanged) {
			t.Errorf("ActivateIfUnchanged = %v, want ErrChanged", err)
		}
		unchanged(t, e, held)
		if err := l.Step(ctx, "still mine"); err != nil {
			t.Errorf("the teardown lost its lease: %v", err)
		}
	})

	for name, change := range map[string]func(e *env, judged lifecycle.Item) (lifecycle.Expect, error){
		"a creator marked it active": func(e *env, judged lifecycle.Item) (lifecycle.Expect, error) {
			return lifecycle.ExpectOf(judged, true), e.client("creator").MarkActive(ctx, tool, region)
		},
		"a creator's mark": func(e *env, judged lifecycle.Item) (lifecycle.Expect, error) {
			_, err := e.client("creator").Mark(ctx, tool, region)
			return lifecycle.ExpectOf(judged, true), err
		},
		"a hold": func(e *env, judged lifecycle.Item) (lifecycle.Expect, error) {
			return lifecycle.ExpectOf(judged, true), e.client("holder").AddHold(ctx, tool, region, tags.ToolSpawn)
		},
		"a lock": func(e *env, judged lifecycle.Item) (lifecycle.Expect, error) {
			_, err := e.client("backstop").LockIfUnchanged(ctx, tool, region, lifecycle.ExpectOf(judged, true))
			return lifecycle.ExpectOf(judged, true), err
		},
		"an active observation": func(e *env, judged lifecycle.Item) (lifecycle.Expect, error) {
			_, _, err := e.client("backstop").Observe(ctx, tool, region, true)
			return lifecycle.ExpectOf(judged, true), err
		},
		"another epoch expected": func(_ *env, judged lifecycle.Item) (lifecycle.Expect, error) {
			x := lifecycle.ExpectOf(judged, true)
			x.Epoch++
			return x, nil
		},
		"another state expected": func(_ *env, judged lifecycle.Item) (lifecycle.Expect, error) {
			x := lifecycle.ExpectOf(judged, true)
			x.State = lifecycle.StateActive
			return x, nil
		},
		"another lease expected": func(_ *env, judged lifecycle.Item) (lifecycle.Expect, error) {
			x := lifecycle.ExpectOf(judged, true)
			x.LeaseToken = "someone's"
			return x, nil
		},
		"another time expected": func(_ *env, judged lifecycle.Item) (lifecycle.Expect, error) {
			x := lifecycle.ExpectOf(judged, true)
			x.LastActivity = x.LastActivity.Add(-time.Millisecond)
			return x, nil
		},
	} {
		t.Run(name+": refused, ErrChanged, nothing written", func(t *testing.T) {
			e := newEnv(t)
			judged := idle(e)
			x, err := change(e, judged)
			if err != nil {
				t.Fatal(err)
			}
			before, _ := e.read(region)
			if err := e.c.ActivateIfUnchanged(ctx, tool, region, x); !errors.Is(err, lifecycle.ErrChanged) {
				t.Errorf("ActivateIfUnchanged = %v, want ErrChanged", err)
			}
			unchanged(t, e, before)
		})
	}

	t.Run("a missing item is refused, never made", func(t *testing.T) {
		// Gone since the read: an item with an epoch, and one with none and
		// no time (SetIdleIfUnchanged's), whose only pin a missing item
		// fails is its state.
		e := newEnv(t)
		judged := idle(e)
		e.advance(grace)
		l, err := e.c.Claim(ctx, tool, region, grace)
		if err != nil {
			t.Fatal(err)
		}
		if err := l.Finish(ctx); err != nil {
			t.Fatal(err)
		}
		fenced, err := e.c.SetIdleIfUnchanged(ctx, tool, lifecycle.ScopeGlobal, lifecycle.Expect{})
		if err != nil || fenced.Epoch != 0 || !fenced.LastActivityAt.IsZero() {
			t.Fatalf("fence: %+v %v", fenced, err)
		}
		if err := e.c.RemoveIfUnchanged(ctx, tool, lifecycle.ScopeGlobal, lifecycle.ExpectOf(fenced, true)); err != nil {
			t.Fatal(err)
		}
		for scope, it := range map[string]lifecycle.Item{region: judged, lifecycle.ScopeGlobal: fenced} {
			if err := e.c.ActivateIfUnchanged(ctx, tool, scope, lifecycle.ExpectOf(it, true)); !errors.Is(err, lifecycle.ErrChanged) {
				t.Errorf("%s: gone since the read: %v, want ErrChanged", scope, err)
			}
			if _, ok := e.read(scope); ok {
				t.Errorf("%s: the item was made", scope)
			}
		}
		// Absent as read: not asked for (not ErrChanged), and nothing
		// sent, though the table is there.
		writes := e.fake().Calls("TransactWriteItems")
		if err := e.c.ActivateIfUnchanged(ctx, tool, region, lifecycle.Expect{}); err == nil || errors.Is(err, lifecycle.ErrChanged) {
			t.Errorf("absent as read: %v", err)
		}
		if n := e.fake().Calls("TransactWriteItems") - writes; n != 0 {
			t.Errorf("absent as read: %d write(s) sent", n)
		}
		if _, ok := e.read(region); ok {
			t.Error("absent as read: the item was made")
		}
		// No table: ErrChanged, and none made.
		e2 := newEnv(t)
		if err := e2.c.ActivateIfUnchanged(ctx, tool, region, lifecycle.Expect{Exists: true, State: lifecycle.StateIdle}); !errors.Is(err, lifecycle.ErrChanged) {
			t.Errorf("no table: %v, want ErrChanged", err)
		}
		if n := len(e2.fake().CreateTableInputs()); n != 0 || e2.fake().Keys(lifecycle.TableName) != nil {
			t.Errorf("no table: %d table(s) made, items %v", n, e2.fake().Keys(lifecycle.TableName))
		}
	})

	t.Run("a closing table", func(t *testing.T) {
		// A live closer's sentinel: ErrTableClosing, nothing written, and
		// the sentinel is left alone.
		e := newEnv(t)
		judged := idle(e)
		putSentinel(t, e, e.clock())
		if err := e.c.ActivateIfUnchanged(ctx, tool, region, lifecycle.ExpectOf(judged, true)); !errors.Is(err, lifecycle.ErrTableClosing) {
			t.Errorf("a live closer's: %v, want ErrTableClosing", err)
		}
		unchanged(t, e, judged)
		if e.fake().Item(lifecycle.TableName, lifecycle.SentinelKey) == nil || e.fake().Calls("DeleteItem") != 0 {
			t.Error("a live closer's sentinel was cleared")
		}
		// A stale one (its closer died): removed, and the write made.
		e2 := newEnv(t)
		judged = idle(e2)
		putSentinel(t, e2, e2.clock().Add(-21*time.Minute))
		if err := e2.c.ActivateIfUnchanged(ctx, tool, region, lifecycle.ExpectOf(judged, true)); err != nil {
			t.Errorf("a stale sentinel: %v", err)
		}
		if it, _ := e2.read(region); it.State != lifecycle.StateActive || e2.fake().Item(lifecycle.TableName, lifecycle.SentinelKey) != nil {
			t.Errorf("a stale sentinel: %+v", it)
		}
		// One back after the clear: once only, then ErrTableClosing.
		e3 := newEnv(t)
		judged = idle(e3)
		writes := e3.fake().Calls("TransactWriteItems")
		e3.fake().Hook = func(_ context.Context, op string) {
			if op == "TransactWriteItems" {
				putSentinel(t, e3, e3.clock().Add(-21*time.Minute))
			}
		}
		if err := e3.c.ActivateIfUnchanged(ctx, tool, region, lifecycle.ExpectOf(judged, true)); !errors.Is(err, lifecycle.ErrTableClosing) {
			t.Errorf("a stale sentinel back: %v, want ErrTableClosing", err)
		}
		if w, d := e3.fake().Calls("TransactWriteItems")-writes, e3.fake().Calls("DeleteItem"); w != 2 || d != 1 {
			t.Errorf("a stale sentinel back: %d writes, %d clears; want 2, 1", w, d)
		}
		e3.fake().Hook = nil
		unchanged(t, e3, judged)
		// A live closer's in its place by the clear: ErrTableClosing, no
		// second write.
		e4 := newEnv(t)
		judged = idle(e4)
		writes = e4.fake().Calls("TransactWriteItems")
		putSentinel(t, e4, e4.clock().Add(-21*time.Minute))
		e4.fake().Hook = func(_ context.Context, op string) {
			if op == "DeleteItem" {
				putSentinel(t, e4, e4.clock())
			}
		}
		if err := e4.c.ActivateIfUnchanged(ctx, tool, region, lifecycle.ExpectOf(judged, true)); !errors.Is(err, lifecycle.ErrTableClosing) {
			t.Errorf("a live closer's in place of a stale one: %v, want ErrTableClosing", err)
		}
		if w := e4.fake().Calls("TransactWriteItems") - writes; w != 1 {
			t.Errorf("a live closer's in place of a stale one: %d writes, want 1", w)
		}
		e4.fake().Hook = nil
		unchanged(t, e4, judged)
		// A clear that fails is its own error: the sentinel is no live
		// closer's.
		e5 := newEnv(t)
		judged = idle(e5)
		writes = e5.fake().Calls("TransactWriteItems")
		putSentinel(t, e5, e5.clock().Add(-21*time.Minute))
		e5.fake().Err = func(op string, _ any) error {
			if op == "DeleteItem" {
				return errors.New("network down")
			}
			return nil
		}
		if err := e5.c.ActivateIfUnchanged(ctx, tool, region, lifecycle.ExpectOf(judged, true)); err == nil || errors.Is(err, lifecycle.ErrChanged) ||
			errors.Is(err, lifecycle.ErrTableClosing) || !strings.Contains(err.Error(), "network down") {
			t.Errorf("a failing clear: %v", err)
		}
		if w := e5.fake().Calls("TransactWriteItems") - writes; w != 1 {
			t.Errorf("a failing clear: %d writes, want 1", w)
		}
	})

	t.Run("a failed write is its error, never retried or waited out", func(t *testing.T) {
		conflict := &types.TransactionCanceledException{Message: aws.String("conflict"),
			CancellationReasons: []types.CancellationReason{{Code: aws.String("None")}, {Code: aws.String("TransactionConflict")}}}
		throttle := &smithy.GenericAPIError{Code: "ThrottlingException", Message: "slow down"}
		for name, failure := range map[string]error{"conflict": conflict, "throttle": throttle, "network": errors.New("network down")} {
			e := newEnv(t)
			judged := idle(e)
			calls := e.fake().Calls("TransactWriteItems")
			e.fake().Err = func(op string, _ any) error {
				if op == "TransactWriteItems" {
					return failure
				}
				return nil
			}
			err := e.c.ActivateIfUnchanged(ctx, tool, region, lifecycle.ExpectOf(judged, true))
			if err == nil || errors.Is(err, lifecycle.ErrChanged) || errors.Is(err, lifecycle.ErrTableClosing) {
				t.Errorf("%s: %v", name, err)
			}
			if n := e.fake().Calls("TransactWriteItems") - calls; n != 1 || len(e.sleeps) != 0 {
				t.Errorf("%s: %d writes, slept %v", name, n, e.sleeps)
			}
			e.fake().Err = nil
			unchanged(t, e, judged)
		}
		if err := newEnv(t).c.ActivateIfUnchanged(ctx, tool, "", lifecycle.Expect{Exists: true}); err == nil || errors.Is(err, lifecycle.ErrChanged) {
			t.Errorf("no scope: %v", err)
		}
	})
}
