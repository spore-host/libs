package lastmile_test

import (
	"context"
	"errors"
	"reflect"
	"strings"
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

// The reap paths' failures, each where it happens: every one ends with a
// note or a warning, nothing deleted that the run could not finish, and no
// lease left held.

const impossibleCond = "attribute_exists(#pk) AND attribute_not_exists(#pk)"

// writeKind names a lifecycle write as these tests fail it: "probe" (a
// permission probe: the impossible condition, or DeleteTable on a probe
// name), "claim", "step" (a lease heartbeat), "finish", "remove" (the
// residue's fence, RemoveIfUnchanged), "sentinel" (the table close's), or ""
// for any other.
func writeKind(op string, in any) string {
	var cond, upd string
	switch v := in.(type) {
	case *dynamodb.UpdateItemInput:
		cond, upd = aws.ToString(v.ConditionExpression), aws.ToString(v.UpdateExpression)
	case *dynamodb.PutItemInput:
		cond = aws.ToString(v.ConditionExpression)
	case *dynamodb.DeleteItemInput:
		cond = aws.ToString(v.ConditionExpression)
	case *dynamodb.TransactWriteItemsInput:
		for _, it := range v.TransactItems {
			if it.ConditionCheck != nil && aws.ToString(it.ConditionCheck.ConditionExpression) == impossibleCond {
				return "probe"
			}
		}
		return ""
	case *dynamodb.DeleteTableInput:
		if aws.ToString(v.TableName) != lifecycle.TableName {
			return "probe"
		}
		return ""
	default:
		return ""
	}
	switch {
	case cond == impossibleCond:
		return "probe"
	case strings.HasPrefix(upd, "SET #state = :teardown, #lease = :lease"):
		return "claim"
	case strings.HasPrefix(upd, "SET #lease.#heartbeat"):
		return "step"
	case op == "DeleteItem" && cond == "#lease.#token = :token":
		return "finish"
	case op == "DeleteItem" && strings.HasSuffix(cond, "AND attribute_not_exists(#holds)"):
		return "remove"
	case op == "PutItem" && strings.Contains(cond, "#since >= :stale"):
		return "sentinel"
	}
	return ""
}

func isWrite(op string) bool {
	for _, w := range writeOps {
		if w == op {
			return true
		}
	}
	return false
}

// failWrites fails region's writes of kind ("" is every write but a probe)
// with err.
func (w *world) failWrites(region, kind string, err error) {
	w.fakes[region].Err = func(op string, in any) error {
		if !isWrite(op) {
			return nil
		}
		k := writeKind(op, in)
		if k == "probe" || (kind != "" && k != kind) {
			return nil
		}
		return err
	}
}

var throttled = ddbErr("ProvisionedThroughputExceededException")

// lost is DynamoDB's answer to a write whose condition fails.
func lost() error {
	return &types.ConditionalCheckFailedException{Message: aws.String("The conditional request failed")}
}

func TestReapResumeFailures(t *testing.T) {
	key := lifecycle.ItemKey(tool, west)
	t.Run("a claim that fails is a warning, and nothing changes", func(t *testing.T) {
		w := newWorld(t)
		w.stale()
		before := w.raw(west, west)
		w.failWrites(west, "claim", throttled)
		d := newReaper(w)
		r := lastmile.Run(ctx, w.opts(reap(d)))
		if !has(r.Warnings, key+": claim: ") || len(d.deletes()) != 0 || len(d.probes()) == 0 {
			t.Errorf("warnings %v, deleted %v, probed %v", r.Warnings, d.deletes(), d.probes())
		}
		if !reflect.DeepEqual(w.raw(west, west), before) {
			t.Error("the item changed")
		}
	})
	t.Run("nothing left to delete: the teardown is finished", func(t *testing.T) {
		w := newWorld(t)
		w.stale()
		var east []footprint.Resource
		for _, x := range w.report.Resources {
			if x.Region != west {
				east = append(east, x)
			}
		}
		w.report.Resources = east
		r := lastmile.Run(ctx, w.opts(reap(newReaper(w))))
		if _, ok := w.item(west); ok || !has(r.Notes, key+": lease finished: the teardown is complete") {
			t.Errorf("item left %v; notes %v, warnings %v", ok, r.Notes, r.Warnings)
		}
	})
	t.Run("a lease taken over before it is finished is left to its holder", func(t *testing.T) {
		w := newWorld(t)
		w.stale()
		w.failWrites(west, "finish", lost())
		r := lastmile.Run(ctx, w.opts(reap(newReaper(w))))
		if !has(r.Notes, key+": the lease was taken over before it could be finished") {
			t.Errorf("notes %v, warnings %v", r.Notes, r.Warnings)
		}
	})
	// Before the claim (libs#79 review): activity live, unreadable, or no
	// Activity at all means no claim, and the crashed teardown is left
	// exactly as it was: not ACTIVE, its idleSince and incomplete kept.
	for name, c := range map[string]struct {
		active func(context.Context, string) (bool, error)
		why    string
	}{
		"activity live":           {func(context.Context, string) (bool, error) { return true, nil }, "not claimed: in use: its activity signals read live"},
		"activity cannot be read": {func(context.Context, string) (bool, error) { return false, errors.New("ec2: throttled") }, "not claimed: cannot tell whether it is in use: activity read failed: ec2: throttled"},
		"no Activity to read":     {nil, "not claimed: FullVisibility is set but Activity is nil"},
	} {
		t.Run("FullVisibility, "+name+" before the claim: not claimed, left as it was", func(t *testing.T) {
			w := newWorld(t)
			w.stale()
			before := w.raw(west, west)
			d := newReaper(w)
			r := lastmile.Run(ctx, w.opts(reap(d), func(o *lastmile.Options) {
				o.FullVisibility, o.Activity = true, c.active
			}))
			if !reflect.DeepEqual(w.raw(west, west), before) || len(d.deletes()) != 0 || len(d.probes()) != 0 {
				t.Errorf("the item changed, or deleted %v, probed %v", d.deletes(), d.probes())
			}
			if !has(r.Notes, "us-west-2: "+c.why) || !hasAction(r.WouldDo, lastmile.KindResumeTeardown, "not taken: ") {
				t.Errorf("notes %v, would %v, warnings %v", r.Notes, r.WouldDo, r.Warnings)
			}
		})
	}
	// Under the lease: live activity releases (activity found), and an
	// activity read that fails suspends (cannot tell: the grace kept).
	for name, c := range map[string]struct {
		under func(context.Context) (bool, error)
		state lifecycle.State
		note  string
	}{
		"activity found under the lease: released": {func(context.Context) (bool, error) { return true, nil }, lifecycle.StateActive, key + ": lease released: activity under the lease"},
		"activity unreadable under the lease: suspended": {func(context.Context) (bool, error) { return false, errors.New("ec2: timeout") }, lifecycle.StateIdle,
			key + ": lease suspended: the activity could not be read under the lease"},
	} {
		t.Run("FullVisibility, "+name+", nothing deleted", func(t *testing.T) {
			w := newWorld(t)
			w.stale()
			it0, _ := w.item(west)
			d := newReaper(w)
			var mu sync.Mutex
			reads := 0
			r := lastmile.Run(ctx, w.opts(reap(d), func(o *lastmile.Options) {
				o.FullVisibility = true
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
					return c.under(actx)
				}
			}))
			it, _ := w.item(west)
			if len(d.deletes()) != 0 || it.Lease != nil || it.State != c.state || !has(r.Notes, c.note) {
				t.Errorf("deleted %v, item %+v, notes %v, warnings %v", d.deletes(), it, r.Notes, r.Warnings)
			}
			if c.state == lifecycle.StateIdle && (!it.Incomplete || !it.IdleSince.Equal(it0.IdleSince)) {
				t.Errorf("item %+v: want incomplete, the grace kept", it)
			}
			w.creatorDoesNotWait(west)
		})
	}
}

func TestReapIdleFailures(t *testing.T) {
	sp := tags.ToolSpawn
	key := lifecycle.ItemKey(sp, west)
	sg := "arn:aws:ec2:us-west-2:123456789012:security-group/sg-1"
	setup := func(t *testing.T, markedAgo time.Duration) *world {
		w := newWorld(t)
		w.report = footprint.NewReport(sp, account, t0)
		r := res(sg, "AWS::EC2::SecurityGroup", west, "spawn-sg", footprint.OwnershipTagged, footprint.ClassResidue)
		r.Tags = tags.For(sp, west, t0, "")
		w.report.Resources = []footprint.Resource{r}
		if err := w.backend.MarkActive(ctx, sp, west); err != nil {
			t.Fatal(err)
		}
		w.advance(markedAgo)
		return w
	}
	opts := func(w *world, d *reaper, active bool) lastmile.Options {
		return w.opts(reap(d), func(o *lastmile.Options) {
			o.Tool, o.FullVisibility = sp, true
			o.Regions = []string{west}
			o.MinInterval = time.Minute
			o.Patterns = []footprint.NamePattern{footprint.MustPattern("", "spawn-.*")}
			o.Activity = func(context.Context, string) (bool, error) { return active, nil }
		})
	}
	long := lifecycle.DefaultMarkBound + time.Hour

	t.Run("an observe that fails is a warning", func(t *testing.T) {
		w := setup(t, long)
		w.failWrites(west, "", throttled)
		r := lastmile.Run(ctx, opts(w, newReaper(w), false))
		if !has(r.Warnings, key+": observe idle: ") {
			t.Errorf("warnings %v", r.Warnings)
		}
	})
	t.Run("in use as observed: a creator marked after the read", func(t *testing.T) {
		w := setup(t, long)
		o := opts(w, newReaper(w), false)
		o.Activity = func(context.Context, string) (bool, error) {
			return false, w.client("creator").MarkActive(ctx, sp, west)
		}
		r := lastmile.Run(ctx, o)
		if !has(r.Notes, key+": in use as observed; nothing to tear down") {
			t.Errorf("notes %v, warnings %v", r.Notes, r.Warnings)
		}
	})
	t.Run("a claim past the grace that fails is a warning", func(t *testing.T) {
		w := setup(t, long)
		d := newReaper(w)
		lastmile.Run(ctx, opts(w, d, false)) // starts the grace
		w.advance(grace + time.Minute)
		w.failWrites(west, "claim", throttled)
		r := lastmile.Run(ctx, opts(w, d, false))
		if !has(r.Warnings, key+": claim: ") || len(d.deletes()) != 0 {
			t.Errorf("warnings %v, deleted %v", r.Warnings, d.deletes())
		}
	})
	t.Run("an active observe that fails is a warning", func(t *testing.T) {
		w := setup(t, long)
		w.failWrites(west, "", throttled)
		r := lastmile.Run(ctx, opts(w, newReaper(w), true))
		if !has(r.Warnings, key+": observe active: ") {
			t.Errorf("warnings %v", r.Warnings)
		}
	})
}

func TestReapResidueFailures(t *testing.T) {
	residue := func(d *reaper) func(*lastmile.Options) {
		return func(o *lastmile.Options) {
			o.Mode, o.Deleter = lastmile.ModeReap, d
			o.Residue = []footprint.Resource{invokeRole()}
		}
	}
	setup := func(t *testing.T) (*world, *reaper) {
		w := newWorld(t)
		w.report.Resources = append(w.report.Resources, invokeRole())
		if err := w.backend.MarkActive(ctx, tags.ToolSpawn, east); err != nil {
			t.Fatal(err)
		}
		return w, newReaper(w)
	}
	global := lifecycle.ItemKey(tool, lifecycle.ScopeGlobal)
	t.Run("a residue it cannot plan: nothing claimed", func(t *testing.T) {
		w, d := setup(t)
		writes := w.writes()
		r := lastmile.Run(ctx, w.opts(residue(d), func(o *lastmile.Options) {
			o.Residue = []footprint.Resource{invokeRole(), invokeRole()} // listed twice
		}))
		if _, ok := w.item(lifecycle.ScopeGlobal); ok || w.writes() != writes || !has(r.Warnings, "global: plan: ") {
			t.Errorf("global item %v, %d writes, warnings %v", ok, w.writes()-writes, r.Warnings)
		}
	})
	t.Run("already gone: nothing claimed", func(t *testing.T) {
		w, d := setup(t)
		w.report.Resources = w.report.Resources[:len(w.report.Resources)-1]
		writes := w.writes()
		lastmile.Run(ctx, w.opts(residue(d)))
		if _, ok := w.item(lifecycle.ScopeGlobal); ok || w.writes() != writes || len(d.probes()) != 0 {
			t.Errorf("global item %v, %d writes, probed %v", ok, w.writes()-writes, d.probes())
		}
	})
	t.Run("the fence write fails: a warning, nothing deleted", func(t *testing.T) {
		w, d := setup(t)
		w.failWrites(east, "", throttled)
		r := lastmile.Run(ctx, w.opts(residue(d)))
		if !has(r.Warnings, "residue: record "+global+" idle to take its lease: ") || len(d.deletes()) != 0 {
			t.Errorf("warnings %v, deleted %v", r.Warnings, d.deletes())
		}
	})
	t.Run("the claim fails after the fence: the fence is removed", func(t *testing.T) {
		w, d := setup(t)
		w.failWrites(east, "claim", throttled)
		r := lastmile.Run(ctx, w.opts(residue(d)))
		if !has(r.Warnings, global+": claim: ") || len(d.deletes()) != 0 ||
			!has(r.Notes, "residue: "+global+", recorded IDLE to fence the residue, is removed") {
			t.Errorf("notes %v, warnings %v, deleted %v", r.Notes, r.Warnings, d.deletes())
		}
		if it, ok := w.item(lifecycle.ScopeGlobal); ok {
			t.Errorf("the fence is left: %+v", it)
		}
		// So the next run judges the residue again, and removes it.
		w.advance(lastmile.DefaultMinInterval + time.Minute)
		w.fakes[east].Err = nil
		lastmile.Run(ctx, w.opts(residue(d)))
		if got := d.deletes(); len(got) != 1 || got[0] != invokeRole().ARN {
			t.Errorf("the next run deleted %v", got)
		}
	})
	t.Run("the fence cannot be removed either: said to be left", func(t *testing.T) {
		w, d := setup(t)
		w.fakes[east].Err = func(op string, in any) error {
			if k := writeKind(op, in); k == "claim" || k == "remove" {
				return throttled
			}
			return nil
		}
		r := lastmile.Run(ctx, w.opts(residue(d)))
		if !has(r.Warnings, "residue: "+global+", recorded IDLE to fence the residue, could not be removed") || len(d.deletes()) != 0 {
			t.Errorf("warnings %v, deleted %v", r.Warnings, d.deletes())
		}
		if it, ok := w.item(lifecycle.ScopeGlobal); !ok || it.State != lifecycle.StateIdle || it.Lease != nil {
			t.Errorf("global item %+v, %v", it, ok)
		}
	})
	t.Run("a creator changes the fence before it is removed: left to the creator", func(t *testing.T) {
		w, d := setup(t)
		w.fakes[east].Err = func(op string, in any) error {
			switch writeKind(op, in) {
			case "claim":
				return throttled
			case "remove":
				w.fakes[east].Err = nil
				if err := w.client("creator").MarkActive(ctx, tool, lifecycle.ScopeGlobal); err != nil {
					t.Error(err)
				}
			}
			return nil
		}
		r := lastmile.Run(ctx, w.opts(residue(d)))
		if !has(r.Notes, "residue: "+global+" changed since it was recorded to fence the residue") {
			t.Errorf("notes %v, warnings %v", r.Notes, r.Warnings)
		}
		if it, ok := w.item(lifecycle.ScopeGlobal); !ok || it.State != lifecycle.StateActive {
			t.Errorf("global item %+v, %v; want the creator's", it, ok)
		}
	})
	t.Run("the lease lost while deleting: stopped, left to its holder", func(t *testing.T) {
		w, d := setup(t)
		w.failWrites(east, "step", lost())
		r := lastmile.Run(ctx, w.opts(residue(d)))
		if !has(r.Notes, "the lease was taken over") || len(d.deletes()) != 0 {
			t.Errorf("notes %v, warnings %v, deleted %v", r.Notes, r.Warnings, d.deletes())
		}
	})
	t.Run("a delete that fails: finished, tried again next run", func(t *testing.T) {
		w, d := setup(t)
		d.del = func(context.Context, footprint.Resource) error { return errors.New("DeleteConflict") }
		r := lastmile.Run(ctx, w.opts(residue(d)))
		if !has(r.Notes, "lease finished: the residue is not all removed; the next run tries again") {
			t.Errorf("notes %v, warnings %v", r.Notes, r.Warnings)
		}
		if _, ok := w.item(lifecycle.ScopeGlobal); ok {
			t.Error("the fence item is left")
		}
	})
}

func TestReapTableCloseFailures(t *testing.T) {
	setup := func(t *testing.T) *world {
		w := newWorld(t)
		w.fakes[eu] = lifecycletest.New()
		w.finish(eu)
		return w
	}
	regions := func(o *lastmile.Options) { o.Regions = []string{east, west, eu} }
	closeAction := func(r lastmile.Result) lastmile.Action {
		for _, x := range r.WouldDo {
			if x.Kind == lastmile.KindCloseTable && x.Region == eu {
				return x
			}
		}
		return lastmile.Action{}
	}
	t.Run("no room left in the budget: not taken", func(t *testing.T) {
		w := setup(t)
		w.fakes[eu].Err = func(op string, _ any) error {
			if op == "Scan" {
				time.Sleep(1300 * time.Millisecond)
			}
			return nil
		}
		r := lastmile.Run(ctx, w.opts(reap(newReaper(w)), regions, func(o *lastmile.Options) { o.Budget = 2 * time.Second }))
		if a := closeAction(r); !strings.Contains(a.Detail, "not taken: ") || len(w.fakes[eu].Deletions()) != 0 {
			t.Errorf("would %v, notes %v", r.WouldDo, r.Notes)
		}
	})
	t.Run("the close fails: a warning", func(t *testing.T) {
		w := setup(t)
		w.failWrites(eu, "sentinel", throttled)
		r := lastmile.Run(ctx, w.opts(reap(newReaper(w)), regions))
		if !has(r.Warnings, "close "+lifecycle.TableName+" in "+eu+": ") || len(w.fakes[eu].Deletions()) != 0 {
			t.Errorf("warnings %v", r.Warnings)
		}
	})
	t.Run("another caller is closing it: a note", func(t *testing.T) {
		w := setup(t)
		w.failWrites(eu, "sentinel", lost())
		r := lastmile.Run(ctx, w.opts(reap(newReaper(w)), regions))
		if !has(r.Notes, lifecycle.TableName+" in "+eu+" not closed: another caller is closing it") {
			t.Errorf("notes %v, warnings %v", r.Notes, r.Warnings)
		}
	})
}

// TestNoTeardownStaleLock: a stale lock in a NoTeardown scope is nothing to
// resume, and the scope is the tool's.
func TestNoTeardownStaleLock(t *testing.T) {
	w := newWorld(t)
	if err := w.backend.MarkActive(ctx, tool, west); err != nil {
		t.Fatal(err)
	}
	w.advance(lifecycle.DefaultMarkBound + grace + time.Hour)
	it, ok, err := w.backend.Get(ctx, tool, west)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.backend.LockIfUnchanged(ctx, tool, west, lifecycle.ExpectOf(it, ok)); err != nil {
		t.Fatal(err)
	}
	w.advance(lifecycle.DefaultStaleAfter + time.Minute)
	for _, mode := range []lastmile.Mode{lastmile.ModeReport, lastmile.ModeReap} {
		r := lastmile.Run(ctx, w.opts(reap(newReaper(w)), func(o *lastmile.Options) {
			o.Mode, o.NoTeardown, o.MinInterval = mode, []string{west}, time.Nanosecond
		}))
		if !has(r.Notes, "went stale") || !has(r.Notes, "lagotto tears this scope down itself (NoTeardown)") || len(r.Did) != 0 {
			t.Errorf("%s: notes %v, did %v", mode, r.Notes, r.Did)
		}
		w.advance(time.Minute)
	}
}

// TestDueStateFile: Due with the default state path (under the home
// directory), with none, and with a file it cannot read.
func TestDueStateFile(t *testing.T) {
	o := lastmile.Options{Tool: tool, Account: account}
	t.Setenv("HOME", t.TempDir())
	if ok, why := lastmile.Due(o); !ok || why != "" {
		t.Errorf("no state file under HOME: due %v (%q)", ok, why)
	}
	t.Setenv("HOME", "")
	if ok, why := lastmile.Due(o); !ok || why == "" {
		t.Errorf("no home directory: due %v (%q), want due with why", ok, why)
	}
	o.StatePath = t.TempDir() // a directory: unreadable as a file
	if ok, why := lastmile.Due(o); !ok || !strings.Contains(why, "unreadable") {
		t.Errorf("an unreadable state file: due %v (%q)", ok, why)
	}
}

// TestResidueNotJudged: the residue is judged only when every scope's item
// can be read, and the global scope's needs a ControlRegion.
func TestResidueNotJudged(t *testing.T) {
	residue := func(o *lastmile.Options) { o.Residue = []footprint.Resource{invokeRole()} }
	w := newWorld(t)
	w.report.Resources = append(w.report.Resources, invokeRole())
	noControl, err := lifecycle.New(lifecycle.Options{
		DynamoDB: func(r string) (lifecycle.API, error) { return w.fakes[r], nil },
		Owner:    "cli", Now: w.clock,
	})
	if err != nil {
		t.Fatal(err)
	}
	r := lastmile.Run(ctx, w.opts(residue, func(o *lastmile.Options) { o.Lifecycle = noControl }))
	if !has(r.Warnings, "residue not judged: the lifecycle Client has no ControlRegion") {
		t.Errorf("no ControlRegion: warnings %v", r.Warnings)
	}
	w = newWorld(t)
	w.report.Resources = append(w.report.Resources, invokeRole())
	w.fakes[west].Err = func(op string, _ any) error {
		if op == "GetItem" {
			return throttled
		}
		return nil
	}
	d := newReaper(w)
	r = lastmile.Run(ctx, w.opts(residue, reap(d), residue))
	if !has(r.Warnings, "residue not judged: read "+lifecycle.ItemKey(tool, west)+": ") || len(d.deletes()) != 0 {
		t.Errorf("a read that fails: warnings %v, deleted %v", r.Warnings, d.deletes())
	}
}

// hasAction reports whether list has an action of kind whose Detail has sub.
func hasAction(list []lastmile.Action, kind lastmile.Kind, sub string) bool {
	for _, a := range list {
		if a.Kind == kind && strings.Contains(a.Detail, sub) {
			return true
		}
	}
	return false
}
