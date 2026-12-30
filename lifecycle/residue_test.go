package lifecycle_test

import (
	"context"
	"errors"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"github.com/spore-host/libs/lifecycle"
	"github.com/spore-host/libs/permission"
	"github.com/spore-host/libs/tags"
)

// The residue marker (libs#118): spawn's self-hosted reaper leaves its
// teardown residue behind when it removes itself, and records it in the
// control region's table so that no tool's closer closes that table first.

const (
	spawn       = tags.ToolSpawn
	invokeRole  = "arn:aws:iam::123456789012:role/spawn-reaper-teardown-invoke"
	teardownGrp = "arn:aws:scheduler:us-east-1:123456789012:schedule-group/spawn-reaper-teardown"
)

var residueKey = lifecycle.ResidueKey(spawn)

// controlTable makes the control region's table, with lagotto's global item
// in it (another tool's, so that a closer keeps it for that).
func controlTable(t *testing.T, e *env) {
	t.Helper()
	if err := e.c.MarkActive(context.Background(), tool, lifecycle.ScopeGlobal); err != nil {
		t.Fatal(err)
	}
}

// globalLease brings spawn's global scope to a claimed teardown.
func globalLease(t *testing.T, e *env) *lifecycle.Lease {
	t.Helper()
	ctx := context.Background()
	if err := e.c.MarkActive(ctx, spawn, lifecycle.ScopeGlobal); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.c.Observe(ctx, spawn, lifecycle.ScopeGlobal, false); err != nil {
		t.Fatal(err)
	}
	e.advance(grace)
	l, err := e.c.Claim(ctx, spawn, lifecycle.ScopeGlobal, grace)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func marker(t *testing.T, e *env) (lifecycle.Residue, bool) {
	t.Helper()
	r, ok, err := e.c.GetResidue(context.Background(), spawn)
	if err != nil {
		t.Fatal(err)
	}
	return r, ok
}

// liveSentinel writes a live closer's sentinel in the control region.
func liveSentinel(t *testing.T, e *env) {
	t.Helper()
	if err := e.fakes[control].PutRaw(lifecycle.TableName, map[string]types.AttributeValue{
		"pk": sAttr(lifecycle.SentinelKey), "token": sAttr("closer"), "owner": sAttr("closer"), "since": sAttr(ts(e.clock())),
	}); err != nil {
		t.Fatal(err)
	}
}

// dropTable deletes the control region's table under the caller.
func dropTable(t *testing.T, e *env) {
	t.Helper()
	if _, err := e.fakes[control].DeleteTable(context.Background(), &dynamodb.DeleteTableInput{TableName: aws.String(lifecycle.TableName)}); err != nil {
		t.Fatal(err)
	}
}

func cancelled(codes ...string) error {
	var reasons []types.CancellationReason
	for _, c := range codes {
		reasons = append(reasons, types.CancellationReason{Code: aws.String(c)})
	}
	return &types.TransactionCanceledException{Message: aws.String("cancelled"), CancellationReasons: reasons}
}

func TestResidueMarkerWriteAndRead(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	if _, ok := marker(t, e); ok {
		t.Fatal("a marker with no table")
	}
	controlTable(t, e)
	if _, ok := marker(t, e); ok {
		t.Fatal("a marker before any write")
	}

	if err := e.c.MarkResidue(ctx, spawn, []string{teardownGrp, " ", invokeRole, teardownGrp}); err != nil {
		t.Fatal(err)
	}
	first, ok := marker(t, e)
	switch {
	case !ok:
		t.Fatal("no marker after MarkResidue")
	case first.Tool != spawn || first.Owner != "tester" || first.Token == "":
		t.Errorf("marker %+v", first)
	case !first.Since.Equal(t0) || !first.MarkedAt.Equal(t0):
		t.Errorf("since %v, marked %v; want %v", first.Since, first.MarkedAt, t0)
	case !reflect.DeepEqual(first.Resources, []string{invokeRole, teardownGrp}):
		t.Errorf("resources %v", first.Resources)
	}

	// Written again: the first write's Since stays, the resources add up,
	// and the token is new.
	e.advance(time.Hour)
	if err := e.client("self-hosted reaper").MarkResidue(ctx, spawn, []string{"arn:aws:scheduler:eu-west-1:123456789012:schedule-group/spawn-reaper-teardown"}); err != nil {
		t.Fatal(err)
	}
	again, _ := marker(t, e)
	if !again.Since.Equal(t0) || !again.MarkedAt.Equal(t0.Add(time.Hour)) || again.Token == first.Token || again.Owner != "self-hosted reaper" || len(again.Resources) != 3 {
		t.Errorf("rewritten marker %+v, first %+v", again, first)
	}
	// None at all is fine too: the marker alone.
	if err := e.c.MarkResidue(ctx, spawn, nil); err != nil {
		t.Fatal(err)
	}
	if r, _ := marker(t, e); len(r.Resources) != 3 {
		t.Errorf("a write with no resources dropped them: %v", r.Resources)
	}

	// Only the control region holds markers, and only valid tools have one.
	noControl := e.client("x", func(o *lifecycle.Options) { o.ControlRegion = "" })
	if err := noControl.MarkResidue(ctx, spawn, nil); err == nil {
		t.Error("MarkResidue with no ControlRegion")
	}
	if _, _, err := noControl.GetResidue(ctx, spawn); err == nil {
		t.Error("GetResidue with no ControlRegion")
	}
	if err := e.c.MarkResidue(ctx, "sp#wn", nil); err == nil {
		t.Error("MarkResidue of an invalid tool")
	}
	noClient := e.client("x", func(o *lifecycle.Options) {
		o.DynamoDB = func(string) (lifecycle.API, error) { return nil, errors.New("no client") }
	})
	if _, _, err := noClient.GetResidue(ctx, spawn); err == nil {
		t.Error("GetResidue with no DynamoDB client")
	}
	if e.fakes[region].Status(lifecycle.TableName) != "" {
		t.Error("a marker write touched a regional table")
	}
	e.fakes[control].Err = func(op string, _ any) error {
		if op == "GetItem" {
			return apiErr("InternalServerError")
		}
		return nil
	}
	if _, _, err := e.c.GetResidue(ctx, spawn); err == nil || !strings.Contains(err.Error(), residueKey) {
		t.Errorf("a failed read: %v", err)
	}
}

// TestResidueMarkerIsNoToolItem: what every ListItems consumer sees. The
// marker carries none of a tool item's attributes, so every version's
// decoder reads it as an item of no tool, scope or state, with nothing in
// use, held, leased, idle or incomplete; this version also names its tool.
func TestResidueMarkerIsNoToolItem(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	controlTable(t, e)
	if err := e.c.MarkResidue(ctx, spawn, []string{invokeRole}); err != nil {
		t.Fatal(err)
	}

	raw := e.fakes[control].Item(lifecycle.TableName, residueKey)
	var attrs []string
	for k := range raw {
		attrs = append(attrs, k)
	}
	sort.Strings(attrs)
	if want := []string{"markedAt", "owner", "pk", "residueOf", "resources", "since", "token"}; !reflect.DeepEqual(attrs, want) {
		t.Fatalf("the marker's attributes are %v, want %v: a tool item's attribute on it reads as one to every reader", attrs, want)
	}

	items, exists, err := e.c.ListItems(ctx, control)
	if err != nil || !exists || len(items) != 2 {
		t.Fatalf("ListItems = %d items, %v, %v; want lagotto's global item and spawn's marker", len(items), exists, err)
	}
	var mk, it *lifecycle.Item
	for i := range items {
		if items[i].ResidueOf != "" {
			mk = &items[i]
		} else {
			it = &items[i]
		}
	}
	if mk == nil || it == nil {
		t.Fatalf("items %+v", items)
	}
	if it.Tool != tool || it.Scope != lifecycle.ScopeGlobal || it.State != lifecycle.StateActive {
		t.Errorf("the tool item %+v", *it)
	}
	if want := (lifecycle.Item{ResidueOf: spawn}); !reflect.DeepEqual(*mk, want) {
		t.Errorf("the marker as listed: %+v, want only ResidueOf", *mk)
	}
	now := e.clock().Add(400 * 24 * time.Hour)
	switch {
	case lifecycle.InUse(*mk, now, 0), e.c.InUse(*mk, 0):
		t.Error("the marker reads as in use")
	case mk.IdleFor(now) != 0:
		t.Error("the marker reads as idle")
	case e.c.LeaseStale(*mk):
		t.Error("the marker reads as a teardown to resume")
	}
	// A reader that keys on a tool and scope never meets it.
	if _, ok, err := e.c.Get(ctx, spawn, lifecycle.ScopeGlobal); ok || err != nil {
		t.Errorf("Get(spawn, global) = %v, %v", ok, err)
	}
}

func TestResidueMarkerKeepsTheTable(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	l := globalLease(t, e)
	if err := l.FinishLeavingResidue(ctx, []string{invokeRole}); err != nil {
		t.Fatal(err)
	}
	closed, err := e.c.CloseTableIfEmpty(ctx, control)
	if err != nil || closed {
		t.Fatalf("CloseTableIfEmpty = %v, %v with only the marker in the table", closed, err)
	}
	f := e.fakes[control]
	if f.Status(lifecycle.TableName) != types.TableStatusActive || f.Item(lifecycle.TableName, lifecycle.SentinelKey) != nil {
		t.Errorf("table %s, sentinel %v", f.Status(lifecycle.TableName), f.Item(lifecycle.TableName, lifecycle.SentinelKey))
	}
	if _, ok := marker(t, e); !ok {
		t.Fatal("the marker is gone")
	}
	// Once it is cleared, the table closes.
	r, _ := marker(t, e)
	if err := e.c.ClearResidueIfUnchanged(ctx, r); err != nil {
		t.Fatal(err)
	}
	if closed, err := e.c.CloseTableIfEmpty(ctx, control); err != nil || !closed {
		t.Errorf("CloseTableIfEmpty after the clear = %v, %v", closed, err)
	}
}

// TestResidueMarkerSurvivesReactivation: a creator activating the global
// scope again leaves the marker as it is, and so does the scope's whole
// teardown: the residue is still in the account.
func TestResidueMarkerSurvivesReactivation(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	if err := globalLease(t, e).FinishLeavingResidue(ctx, []string{invokeRole}); err != nil {
		t.Fatal(err)
	}
	want, _ := marker(t, e)
	check := func(after string) {
		t.Helper()
		if got, ok := marker(t, e); !ok || !reflect.DeepEqual(got, want) {
			t.Fatalf("after %s: marker %+v (%v), want %+v", after, got, ok, want)
		}
	}
	creator := e.client("creator")
	if err := creator.MarkActive(ctx, spawn, lifecycle.ScopeGlobal); err != nil {
		t.Fatal(err)
	}
	check("MarkActive")
	tok, err := creator.Mark(ctx, spawn, lifecycle.ScopeGlobal)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := creator.MarkDone(ctx, spawn, lifecycle.ScopeGlobal, tok); err != nil {
		t.Fatal(err)
	}
	check("Mark and MarkDone")
	if err := creator.AddHold(ctx, spawn, lifecycle.ScopeGlobal, tags.ToolCalque); err != nil {
		t.Fatal(err)
	}
	if err := creator.RemoveHold(ctx, spawn, lifecycle.ScopeGlobal, tags.ToolCalque); err != nil {
		t.Fatal(err)
	}
	check("AddHold and RemoveHold")
	e.advance(2 * time.Hour)
	if _, _, err := e.c.Observe(ctx, spawn, lifecycle.ScopeGlobal, false); err != nil {
		t.Fatal(err)
	}
	e.advance(grace)
	l, err := e.c.Claim(ctx, spawn, lifecycle.ScopeGlobal, grace)
	if err != nil {
		t.Fatal(err)
	}
	check("Observe and Claim")
	if err := l.Finish(ctx); err != nil {
		t.Fatal(err)
	}
	check("Finish")
	if closed, _ := e.c.CloseTableIfEmpty(ctx, control); closed {
		t.Error("the table closed over the marker")
	}
}

// TestResidueMarkerIsNotWrittenIntoAClosingTable: the sentinel check in the
// marker's transaction. Without it, a marker written after a closer's scan
// would be deleted with the table, and its writer told it was written.
func TestResidueMarkerIsNotWrittenIntoAClosingTable(t *testing.T) {
	ctx := context.Background()

	t.Run("between the closer's scan and its delete: refused, and the table goes", func(t *testing.T) {
		e := newEnv(t)
		controlTable(t, e)
		// Its only item goes, so the closer finds the table empty.
		f := e.fakes[control]
		for _, k := range f.Keys(lifecycle.TableName) {
			if _, err := f.DeleteItem(ctx, &dynamodb.DeleteItemInput{TableName: aws.String(lifecycle.TableName), Key: map[string]types.AttributeValue{"pk": sAttr(k)}}); err != nil {
				t.Fatal(err)
			}
		}
		var markErr error
		ran := false
		f.Hook = func(_ context.Context, op string) {
			// The closer's re-read of its sentinel, after its scan found
			// the table empty, and before its DeleteTable.
			if op == "GetItem" && !ran && f.Item(lifecycle.TableName, lifecycle.SentinelKey) != nil {
				ran = true
				markErr = e.client("self-hosted reaper").MarkResidue(ctx, spawn, []string{invokeRole})
			}
		}
		closed, err := e.client("closer").CloseTableIfEmpty(ctx, control)
		if err != nil || !closed {
			t.Fatalf("CloseTableIfEmpty = %v, %v", closed, err)
		}
		if !ran {
			t.Fatal("the marker write never ran")
		}
		if !errors.Is(markErr, lifecycle.ErrTableClosing) {
			t.Errorf("MarkResidue = %v; want ErrTableClosing, not a marker written into a table that is closing", markErr)
		}
		for _, d := range f.Deletions() {
			for _, k := range d.Keys {
				if k == residueKey {
					t.Errorf("the table was deleted with the marker in it: %v", d.Keys)
				}
			}
		}
		// And after: no table, no marker, none made.
		if err := e.c.MarkResidue(ctx, spawn, nil); !errors.Is(err, lifecycle.ErrNoTable) {
			t.Errorf("MarkResidue with no table = %v, want ErrNoTable", err)
		}
		if f.Status(lifecycle.TableName) != "" || len(f.CreateTableInputs()) != 1 {
			t.Errorf("table %q, creates %d: a marker write made a table", f.Status(lifecycle.TableName), len(f.CreateTableInputs()))
		}
	})

	t.Run("written before the closer's sentinel: the closer keeps the table", func(t *testing.T) {
		e := newEnv(t)
		controlTable(t, e)
		f := e.fakes[control]
		if _, err := f.DeleteItem(ctx, &dynamodb.DeleteItemInput{TableName: aws.String(lifecycle.TableName), Key: map[string]types.AttributeValue{"pk": sAttr(lifecycle.ItemKey(tool, lifecycle.ScopeGlobal))}}); err != nil {
			t.Fatal(err)
		}
		if err := e.c.MarkResidue(ctx, spawn, nil); err != nil {
			t.Fatal(err)
		}
		if closed, err := e.client("closer").CloseTableIfEmpty(ctx, control); err != nil || closed {
			t.Errorf("CloseTableIfEmpty = %v, %v", closed, err)
		}
	})

	t.Run("a live sentinel: waited for, then refused", func(t *testing.T) {
		e := newEnv(t)
		controlTable(t, e)
		liveSentinel(t, e)
		err := e.c.MarkResidue(ctx, spawn, nil)
		if !errors.Is(err, lifecycle.ErrTableClosing) || !strings.Contains(err.Error(), "gave up after 4 attempts") {
			t.Errorf("MarkResidue = %v", err)
		}
		if _, ok := marker(t, e); ok {
			t.Error("a marker under a live sentinel")
		}
		if len(e.sleeps) != 3 {
			t.Errorf("slept %v, want three polls", e.sleeps)
		}
	})

	t.Run("the sentinel goes while it waits: written", func(t *testing.T) {
		e := newEnv(t)
		controlTable(t, e)
		liveSentinel(t, e)
		e.onSleep = func(int) {
			_, _ = e.fakes[control].DeleteItem(ctx, &dynamodb.DeleteItemInput{TableName: aws.String(lifecycle.TableName), Key: map[string]types.AttributeValue{"pk": sAttr(lifecycle.SentinelKey)}})
		}
		if err := e.c.MarkResidue(ctx, spawn, nil); err != nil {
			t.Fatal(err)
		}
		if _, ok := marker(t, e); !ok || len(e.sleeps) != 1 {
			t.Errorf("marker %v, sleeps %v", ok, e.sleeps)
		}
	})

	t.Run("a dead closer's sentinel: removed, and written at once", func(t *testing.T) {
		e := newEnv(t)
		controlTable(t, e)
		liveSentinel(t, e)
		e.advance(lifecycle.DefaultStaleAfter + time.Minute)
		if err := e.c.MarkResidue(ctx, spawn, nil); err != nil {
			t.Fatal(err)
		}
		if _, ok := marker(t, e); !ok || len(e.sleeps) != 0 || e.fakes[control].Item(lifecycle.TableName, lifecycle.SentinelKey) != nil {
			t.Errorf("marker %v, sleeps %v", ok, e.sleeps)
		}
	})

	t.Run("a dead closer's sentinel that cannot be removed: the error", func(t *testing.T) {
		e := newEnv(t)
		controlTable(t, e)
		liveSentinel(t, e)
		e.advance(lifecycle.DefaultStaleAfter + time.Minute)
		e.fakes[control].Err = func(op string, _ any) error {
			if op == "DeleteItem" {
				return apiErr("AccessDeniedException")
			}
			return nil
		}
		if err := e.c.MarkResidue(ctx, spawn, nil); err == nil || !strings.Contains(err.Error(), "remove stale closing sentinel") || !strings.Contains(err.Error(), "AccessDeniedException") {
			t.Errorf("MarkResidue = %v", err)
		}
		if _, ok := marker(t, e); ok {
			t.Error("a marker under the sentinel")
		}
	})
}

func TestResidueMarkerWriteRetries(t *testing.T) {
	ctx := context.Background()
	failing := func(t *testing.T, errs ...error) (*env, *int) {
		e := newEnv(t)
		controlTable(t, e)
		n := 0
		e.fakes[control].Err = func(op string, _ any) error {
			if op != "TransactWriteItems" {
				return nil
			}
			n++
			if n <= len(errs) {
				return errs[n-1]
			}
			return nil
		}
		return e, &n
	}
	t.Run("a throttle and a conflict: tried again", func(t *testing.T) {
		e, n := failing(t, apiErr("ThrottlingException"), cancelled("None", "TransactionConflict"))
		if err := e.c.MarkResidue(ctx, spawn, nil); err != nil {
			t.Fatal(err)
		}
		if _, ok := marker(t, e); !ok || *n != 3 || len(e.sleeps) != 2 {
			t.Errorf("marker %v after %d tries, sleeps %v", ok, *n, e.sleeps)
		}
	})
	t.Run("always throttled: gives up after four tries", func(t *testing.T) {
		e, n := failing(t, apiErr("ThrottlingException"), apiErr("ThrottlingException"), apiErr("ThrottlingException"), apiErr("ThrottlingException"))
		err := e.c.MarkResidue(ctx, spawn, nil)
		if err == nil || !strings.Contains(err.Error(), "ThrottlingException") || *n != 4 {
			t.Errorf("MarkResidue = %v after %d tries", err, *n)
		}
	})
	t.Run("any other error: at once", func(t *testing.T) {
		e, n := failing(t, apiErr("ValidationException"))
		if err := e.c.MarkResidue(ctx, spawn, nil); err == nil || *n != 1 {
			t.Errorf("MarkResidue = %v after %d tries", err, *n)
		}
	})
	t.Run("a cancelled wait", func(t *testing.T) {
		e, _ := failing(t, apiErr("ThrottlingException"))
		c, cancel := context.WithCancel(ctx)
		cancel()
		if err := e.c.MarkResidue(c, spawn, nil); !errors.Is(err, context.Canceled) {
			t.Errorf("MarkResidue = %v", err)
		}
	})
	t.Run("no token", func(t *testing.T) {
		e := newEnv(t)
		controlTable(t, e)
		c := e.client("x", func(o *lifecycle.Options) { o.Rand = strings.NewReader("") })
		if err := c.MarkResidue(ctx, spawn, nil); err == nil {
			t.Error("MarkResidue with no randomness")
		}
	})
}

func TestFinishLeavingResidue(t *testing.T) {
	ctx := context.Background()
	t.Run("the global item goes and the marker is written, at once", func(t *testing.T) {
		e := newEnv(t)
		l := globalLease(t, e)
		calls := e.fakes[control].Calls("TransactWriteItems")
		if err := l.FinishLeavingResidue(ctx, []string{invokeRole, teardownGrp}); err != nil {
			t.Fatal(err)
		}
		if n := e.fakes[control].Calls("TransactWriteItems") - calls; n != 1 {
			t.Errorf("%d transactions, want one", n)
		}
		if _, ok, _ := e.c.Get(ctx, spawn, lifecycle.ScopeGlobal); ok {
			t.Error("the global item is left")
		}
		if r, ok := marker(t, e); !ok || len(r.Resources) != 2 {
			t.Errorf("marker %+v, %v", r, ok)
		}
		if err := l.Step(ctx, "x"); !errors.Is(err, lifecycle.ErrLeaseLost) {
			t.Errorf("Step after the finish = %v", err)
		}
		if err := l.FinishLeavingResidue(ctx, nil); !errors.Is(err, lifecycle.ErrLeaseLost) {
			t.Errorf("a second finish = %v", err)
		}
	})
	t.Run("a live sentinel: neither is written, and the lease is still held", func(t *testing.T) {
		e := newEnv(t)
		l := globalLease(t, e)
		liveSentinel(t, e)
		if err := l.FinishLeavingResidue(ctx, nil); !errors.Is(err, lifecycle.ErrTableClosing) {
			t.Fatalf("FinishLeavingResidue = %v", err)
		}
		if it, ok, _ := e.c.Get(ctx, spawn, lifecycle.ScopeGlobal); !ok || it.Lease == nil || it.Lease.Token != l.Token() {
			t.Errorf("the global item %+v, %v", it, ok)
		}
		if _, ok := marker(t, e); ok {
			t.Error("a marker under a live sentinel")
		}
		// Once the closer has gone, the same lease finishes.
		if _, err := e.fakes[control].DeleteItem(ctx, &dynamodb.DeleteItemInput{TableName: aws.String(lifecycle.TableName), Key: map[string]types.AttributeValue{"pk": sAttr(lifecycle.SentinelKey)}}); err != nil {
			t.Fatal(err)
		}
		if err := l.Step(ctx, "again"); err != nil {
			t.Fatal(err)
		}
		if err := l.FinishLeavingResidue(ctx, nil); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("the lease lost: the marker written alone, the creator's item kept", func(t *testing.T) {
		e := newEnv(t)
		l := globalLease(t, e)
		e.advance(lifecycle.DefaultStaleAfter + time.Minute)
		if err := e.client("creator").MarkActive(ctx, spawn, lifecycle.ScopeGlobal); err != nil {
			t.Fatal(err)
		}
		err := l.FinishLeavingResidue(ctx, []string{invokeRole})
		if !errors.Is(err, lifecycle.ErrLeaseLost) || !strings.Contains(err.Error(), "written alone") {
			t.Errorf("FinishLeavingResidue = %v", err)
		}
		if it, ok, _ := e.c.Get(ctx, spawn, lifecycle.ScopeGlobal); !ok || it.State != lifecycle.StateActive || it.Lease != nil {
			t.Errorf("the creator's item %+v, %v", it, ok)
		}
		if r, ok := marker(t, e); !ok || !reflect.DeepEqual(r.Resources, []string{invokeRole}) {
			t.Errorf("marker %+v, %v", r, ok)
		}
	})
	t.Run("the lease lost, and the marker alone fails too: both said", func(t *testing.T) {
		e := newEnv(t)
		l := globalLease(t, e)
		e.advance(lifecycle.DefaultStaleAfter + time.Minute)
		if err := e.client("creator").MarkActive(ctx, spawn, lifecycle.ScopeGlobal); err != nil {
			t.Fatal(err)
		}
		n := 0
		e.fakes[control].Err = func(op string, _ any) error {
			if op == "TransactWriteItems" {
				if n++; n > 1 {
					return apiErr("ValidationException")
				}
			}
			return nil
		}
		err := l.FinishLeavingResidue(ctx, nil)
		if !errors.Is(err, lifecycle.ErrLeaseLost) || !strings.Contains(err.Error(), "the residue marker alone") || !strings.Contains(err.Error(), "ValidationException") {
			t.Errorf("FinishLeavingResidue = %v", err)
		}
	})
	t.Run("the table gone: lost, and no marker", func(t *testing.T) {
		e := newEnv(t)
		l := globalLease(t, e)
		dropTable(t, e)
		err := l.FinishLeavingResidue(ctx, nil)
		if !errors.Is(err, lifecycle.ErrLeaseLost) || !errors.Is(err, lifecycle.ErrNoTable) {
			t.Errorf("FinishLeavingResidue = %v", err)
		}
	})
	t.Run("only a claim on the global scope", func(t *testing.T) {
		e := newEnv(t)
		regional := e.idleAndClaim(t)
		if err := regional.FinishLeavingResidue(ctx, nil); err == nil || !strings.Contains(err.Error(), "global scope's") {
			t.Errorf("a regional lease: %v", err)
		}
		if !e.has(ctx, tool, region) {
			t.Error("a refused finish removed the regional item")
		}
		controlTable(t, e)
		it, _, _ := e.c.Get(ctx, tool, lifecycle.ScopeGlobal)
		lock, err := e.c.LockIfUnchanged(ctx, tool, lifecycle.ScopeGlobal, lifecycle.ExpectOf(it, true))
		if err != nil {
			t.Fatal(err)
		}
		if err := lock.FinishLeavingResidue(ctx, nil); !errors.Is(err, lifecycle.ErrNotALock) {
			t.Errorf("a lock: %v", err)
		}
		if _, ok := marker(t, e); ok {
			t.Error("a refused finish wrote a marker")
		}
	})
}

// has reports whether tl's item in scope exists.
func (e *env) has(ctx context.Context, tl tags.Tool, scope string) bool {
	_, ok, err := e.c.Get(ctx, tl, scope)
	if err != nil {
		e.t.Fatal(err)
	}
	return ok
}

func TestClearResidueIfUnchanged(t *testing.T) {
	ctx := context.Background()
	setup := func(t *testing.T) (*env, lifecycle.Residue) {
		e := newEnv(t)
		controlTable(t, e)
		if err := e.c.MarkResidue(ctx, spawn, []string{invokeRole}); err != nil {
			t.Fatal(err)
		}
		r, _ := marker(t, e)
		return e, r
	}
	t.Run("as read: removed", func(t *testing.T) {
		e, r := setup(t)
		if err := e.c.ClearResidueIfUnchanged(ctx, r); err != nil {
			t.Fatal(err)
		}
		if _, ok := marker(t, e); ok {
			t.Error("the marker is left")
		}
		if !e.has(ctx, tool, lifecycle.ScopeGlobal) {
			t.Error("another tool's item went with it")
		}
		// Gone already: nil.
		if err := e.c.ClearResidueIfUnchanged(ctx, r); err != nil {
			t.Errorf("a second clear = %v", err)
		}
	})
	t.Run("written again since it was read: left", func(t *testing.T) {
		e, r := setup(t)
		e.advance(time.Minute)
		if err := e.client("self-hosted reaper").MarkResidue(ctx, spawn, nil); err != nil {
			t.Fatal(err)
		}
		if err := e.c.ClearResidueIfUnchanged(ctx, r); !errors.Is(err, lifecycle.ErrChanged) {
			t.Errorf("ClearResidueIfUnchanged = %v", err)
		}
		if _, ok := marker(t, e); !ok {
			t.Error("a marker written since was removed")
		}
	})
	t.Run("a marker with no token", func(t *testing.T) {
		e, _ := setup(t)
		if err := e.fakes[control].PutRaw(lifecycle.TableName, map[string]types.AttributeValue{"pk": sAttr(residueKey), "residueOf": sAttr("spawn")}); err != nil {
			t.Fatal(err)
		}
		r, _ := marker(t, e)
		if r.Token != "" {
			t.Fatalf("token %q", r.Token)
		}
		if err := e.c.MarkResidue(ctx, spawn, nil); err != nil {
			t.Fatal(err)
		}
		if err := e.c.ClearResidueIfUnchanged(ctx, r); !errors.Is(err, lifecycle.ErrChanged) {
			t.Errorf("tokenless as read, tokened now: %v", err)
		}
		if err := e.fakes[control].PutRaw(lifecycle.TableName, map[string]types.AttributeValue{"pk": sAttr(residueKey)}); err != nil {
			t.Fatal(err)
		}
		if err := e.c.ClearResidueIfUnchanged(ctx, r); err != nil {
			t.Errorf("tokenless as read and now: %v", err)
		}
		if _, ok := marker(t, e); ok {
			t.Error("the tokenless marker is left")
		}
	})
	t.Run("no table: nil", func(t *testing.T) {
		e := newEnv(t)
		if err := e.c.ClearResidueIfUnchanged(ctx, lifecycle.Residue{Tool: spawn, Token: "x"}); err != nil {
			t.Errorf("ClearResidueIfUnchanged = %v", err)
		}
	})
	t.Run("a failure: the error", func(t *testing.T) {
		e, r := setup(t)
		e.fakes[control].Err = func(op string, _ any) error {
			if op == "DeleteItem" {
				return apiErr("AccessDeniedException")
			}
			return nil
		}
		if err := e.c.ClearResidueIfUnchanged(ctx, r); err == nil || errors.Is(err, lifecycle.ErrChanged) {
			t.Errorf("ClearResidueIfUnchanged = %v", err)
		}
		if err := e.c.ClearResidueIfUnchanged(ctx, lifecycle.Residue{Tool: "a#b"}); err == nil {
			t.Error("an invalid tool")
		}
	})
}

func TestLeaseClearResidue(t *testing.T) {
	ctx := context.Background()
	setup := func(t *testing.T) (*env, *lifecycle.Lease, lifecycle.Residue) {
		e := newEnv(t)
		if err := e.client("self-hosted reaper").MarkResidue(ctx, spawn, []string{invokeRole}); !errors.Is(err, lifecycle.ErrNoTable) {
			t.Fatalf("a marker before the table: %v", err)
		}
		l := globalLease(t, e)
		if err := e.client("self-hosted reaper").MarkResidue(ctx, spawn, []string{invokeRole}); err != nil {
			t.Fatal(err)
		}
		r, _ := marker(t, e)
		return e, l, r
	}
	t.Run("under the lease, as read: removed, the lease still held", func(t *testing.T) {
		e, l, r := setup(t)
		if err := l.ClearResidue(ctx, r); err != nil {
			t.Fatal(err)
		}
		if _, ok := marker(t, e); ok {
			t.Error("the marker is left")
		}
		if err := l.ClearResidue(ctx, r); err != nil {
			t.Errorf("gone already: %v", err)
		}
		if err := l.Step(ctx, "after"); err != nil {
			t.Errorf("the lease after the clear: %v", err)
		}
		if err := l.Finish(ctx); err != nil {
			t.Fatal(err)
		}
		if closed, err := e.c.CloseTableIfEmpty(ctx, control); err != nil || !closed {
			t.Errorf("CloseTableIfEmpty = %v, %v", closed, err)
		}
	})
	t.Run("written again since it was read: left", func(t *testing.T) {
		e, l, r := setup(t)
		e.advance(time.Minute)
		if err := e.client("the next self-removal").MarkResidue(ctx, spawn, nil); err != nil {
			t.Fatal(err)
		}
		if err := l.ClearResidue(ctx, r); !errors.Is(err, lifecycle.ErrChanged) {
			t.Errorf("ClearResidue = %v", err)
		}
		if _, ok := marker(t, e); !ok {
			t.Error("a marker written since was removed")
		}
		if err := l.Step(ctx, "after"); err != nil {
			t.Errorf("the lease after a refused clear: %v", err)
		}
	})
	t.Run("the lease lost: left, and the lease done", func(t *testing.T) {
		e, l, r := setup(t)
		e.advance(lifecycle.DefaultStaleAfter + time.Minute)
		if err := e.client("creator").MarkActive(ctx, spawn, lifecycle.ScopeGlobal); err != nil {
			t.Fatal(err)
		}
		if err := l.ClearResidue(ctx, r); !errors.Is(err, lifecycle.ErrLeaseLost) {
			t.Errorf("ClearResidue = %v", err)
		}
		if _, ok := marker(t, e); !ok {
			t.Error("cleared under a lost lease")
		}
		if err := l.ClearResidue(ctx, r); !errors.Is(err, lifecycle.ErrLeaseLost) {
			t.Errorf("after the loss: %v", err)
		}
	})
	t.Run("the table gone: lost", func(t *testing.T) {
		e, l, r := setup(t)
		dropTable(t, e)
		if err := l.ClearResidue(ctx, r); !errors.Is(err, lifecycle.ErrLeaseLost) {
			t.Errorf("ClearResidue = %v", err)
		}
		if err := l.Finish(ctx); !errors.Is(err, lifecycle.ErrLeaseLost) {
			t.Errorf("Finish after = %v", err)
		}
	})
	t.Run("a conflict or a failure: an error, nothing changed", func(t *testing.T) {
		for _, fail := range []error{cancelled("None", "TransactionConflict"), apiErr("InternalServerError")} {
			e, l, r := setup(t)
			e.fakes[control].Err = func(op string, _ any) error {
				if op == "TransactWriteItems" {
					return fail
				}
				return nil
			}
			err := l.ClearResidue(ctx, r)
			if err == nil || errors.Is(err, lifecycle.ErrChanged) || errors.Is(err, lifecycle.ErrLeaseLost) {
				t.Errorf("%v: ClearResidue = %v", fail, err)
			}
			e.fakes[control].Err = nil
			if _, ok := marker(t, e); !ok {
				t.Errorf("%v: the marker went", fail)
			}
			if err := l.Step(ctx, "after"); err != nil {
				t.Errorf("%v: the lease: %v", fail, err)
			}
		}
	})
	t.Run("only the global lease of the marker's tool", func(t *testing.T) {
		e, l, r := setup(t)
		other := r
		other.Tool = tool
		if err := l.ClearResidue(ctx, other); err == nil {
			t.Error("another tool's marker")
		}
		if err := e.idleAndClaim(t).ClearResidue(ctx, r); err == nil {
			t.Error("a regional lease")
		}
		controlTable(t, e)
		it, _, _ := e.c.Get(ctx, tool, lifecycle.ScopeGlobal)
		lock, err := e.c.LockIfUnchanged(ctx, tool, lifecycle.ScopeGlobal, lifecycle.ExpectOf(it, true))
		if err != nil {
			t.Fatal(err)
		}
		if err := lock.ClearResidue(ctx, lifecycle.Residue{Tool: tool}); !errors.Is(err, lifecycle.ErrNotALock) {
			t.Errorf("a lock: %v", err)
		}
		if _, ok := marker(t, e); !ok {
			t.Error("a refused clear removed the marker")
		}
	})
}

func TestProbeClearResidue(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	if err := e.c.ProbeClearResidue(ctx, spawn); !errors.Is(err, lifecycle.ErrNoTable) || permission.Denied(err) {
		t.Errorf("no table: %v", err)
	}
	globalLease(t, e)
	if err := e.c.MarkResidue(ctx, spawn, nil); err != nil {
		t.Fatal(err)
	}
	f := e.fakes[control]
	before := snapshot(f)
	if err := e.c.ProbeClearResidue(ctx, spawn); err != nil {
		t.Fatalf("ProbeClearResidue = %v", err)
	}
	if got := snapshot(f); !reflect.DeepEqual(got, before) {
		t.Errorf("the probe changed the table:\n before %v\n after  %v", before, got)
	}
	f.Err = func(op string, _ any) error {
		if op == "TransactWriteItems" {
			return apiErr("AccessDeniedException")
		}
		return nil
	}
	if err := e.c.ProbeClearResidue(ctx, spawn); !permission.Denied(err) {
		t.Errorf("denied: %v", err)
	}
	if err := e.c.ProbeClearResidue(ctx, "a#b"); err == nil {
		t.Error("an invalid tool")
	}
}
