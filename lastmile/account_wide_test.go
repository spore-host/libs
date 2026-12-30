package lastmile_test

import (
	"context"
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/spore-host/libs/footprint"
	"github.com/spore-host/libs/lastmile"
	"github.com/spore-host/libs/lifecycle"
)

// libs#119: a tool whose teardown lease is account-wide (calque's) sets
// Options.AccountWideLease. The global scope's plan is then every row of the
// footprint, in every region, and no region's scope plans one.

const (
	awRole   = "arn:aws:iam::123456789012:role/lagotto-worker"
	awEastSG = "arn:aws:ec2:us-east-1:123456789012:security-group/sg-east"
	awWestQ  = "arn:aws:sqs:us-west-2:123456789012:lagotto-pool-a"
	awWestSG = "arn:aws:ec2:us-west-2:123456789012:security-group/sg-west"
	awEUSG   = "arn:aws:ec2:eu-west-1:123456789012:security-group/sg-eu" // eu is not in Regions
)

var (
	awAll     = []string{awRole, awEastSG, awWestQ, awWestSG, awEUSG}
	globalKey = lifecycle.ItemKey(tool, lifecycle.ScopeGlobal)
)

// accountWideRows is the footprint of a tool whose one lease is the global
// scope's: IAM in the global scope, and rows in two of Regions (east, west)
// and in a region Regions does not list (eu), all its own and idle.
func accountWideRows() []footprint.Resource {
	return []footprint.Resource{
		res(awRole, "AWS::IAM::Role", lifecycle.ScopeGlobal, "lagotto-worker", footprint.OwnershipTagged, footprint.ClassResidue),
		res(awEastSG, "AWS::EC2::SecurityGroup", east, "lagotto-nfs-sg", footprint.OwnershipTagged, footprint.ClassResidue),
		res(awWestQ, "AWS::SQS::Queue", west, "lagotto-pool-a", footprint.OwnershipTagged, footprint.ClassResidue),
		res(awWestSG, "AWS::EC2::SecurityGroup", west, "lagotto-nfs-sg", footprint.OwnershipTagged, footprint.ClassResidue),
		res(awEUSG, "AWS::EC2::SecurityGroup", eu, "lagotto-nfs-sg", footprint.OwnershipTagged, footprint.ClassResidue),
	}
}

// accountWide is a world whose account-wide lease went stale mid-teardown,
// as an interrupted `calque teardown --mode reap` leaves it. West's table is
// there and empty; east's, the control region's, holds the stale global
// item. Its reaper counts each resource's Describe.
func accountWide(t *testing.T) (*world, *reaper, *describes) {
	t.Helper()
	w := newWorld(t)
	w.finish(west) // west's table is left empty
	w.report.Resources = accountWideRows()
	w.claim(lifecycle.ScopeGlobal)
	w.advance(lifecycle.DefaultStaleAfter + time.Minute)
	d := newReaper(w)
	n := &describes{n: map[string]int{}}
	d.describe = n.add
	return w, d, n
}

func accountWideLease(o *lastmile.Options) { o.AccountWideLease = true }

// describes counts Describe calls by ARN.
type describes struct {
	mu sync.Mutex
	n  map[string]int
}

func (c *describes) add(r footprint.Resource) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.n[r.ARN]++
}

func (c *describes) get() map[string]int {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := map[string]int{}
	for k, v := range c.n {
		out[k] = v
	}
	return out
}

// setClass sets the class of the footprint row arn.
func setClass(w *world, arn string, class footprint.Class) {
	w.t.Helper()
	for i := range w.report.Resources {
		if w.report.Resources[i].ARN == arn {
			w.report.Resources[i].Class = class
			return
		}
	}
	w.t.Fatalf("no row %s", arn)
}

// noProbe is a Prober's answer for a delete it cannot check (an SQS queue's).
func noProbe(arn string) func(footprint.Resource) error {
	return func(r footprint.Resource) error {
		if r.ARN == arn {
			return fmt.Errorf("%w: SQS has no dry run", footprint.ErrNoProbe)
		}
		return nil
	}
}

// deletesIn is the KindDelete actions of as, as "scope region target".
func deletesIn(as []lastmile.Action) []string {
	var out []string
	for _, a := range as {
		if a.Kind == lastmile.KindDelete {
			out = append(out, a.Scope+" "+a.Region+" "+a.Target)
		}
	}
	return out
}

// TestAccountWideLeaseReport: report mode reports a resume of the stale
// account-wide lease whose plan is the whole footprint, in every region, in
// the global scope, once; the regions' own scopes plan nothing. It writes,
// probes and deletes nothing.
func TestAccountWideLeaseReport(t *testing.T) {
	w, d, n := accountWide(t)
	setClass(w, awWestSG, footprint.ClassActive) // in use
	d.can = noProbe(awWestQ)                     // report mode never probes
	before, writes := w.raw(east, lifecycle.ScopeGlobal), w.writes()
	r := lastmile.Run(ctx, w.opts(accountWideLease, func(o *lastmile.Options) { o.Deleter = d }))

	want := []string{
		"close-table " + west + " " + west + " " + lifecycle.TableName,
		"resume-teardown global global " + globalKey,
		"delete global global " + awRole,
		"delete global " + east + " " + awEastSG,
		"delete global " + west + " " + awWestQ,
		"delete global " + eu + " " + awEUSG,
	}
	if got := seq(r.WouldDo, lastmile.KindResumeTeardown, lastmile.KindDelete, lastmile.KindCloseTable); !reflect.DeepEqual(got, want) {
		t.Errorf("would\n %v\nwant\n %v\nnotes %v; warnings %v", got, want, r.Notes, r.Warnings)
	}
	if !has(r.Notes, "global: "+awWestSG+": refused (in use") {
		t.Errorf("the row in use is not noted refused, in the global scope: %v", r.Notes)
	}
	for _, sc := range []string{east, west} {
		if !has(r.Notes, lifecycle.ItemKey(tool, sc)+": idle check skipped: lagotto's teardown lease is account-wide") {
			t.Errorf("%s's scope: notes %v", sc, r.Notes)
		}
	}
	// One plan: each row read once (the one in use is refused unread).
	wantDesc := map[string]int{awRole: 1, awEastSG: 1, awWestQ: 1, awEUSG: 1}
	if got := n.get(); !reflect.DeepEqual(got, wantDesc) {
		t.Errorf("describes %v, want %v", got, wantDesc)
	}
	if w.writes() != writes || !reflect.DeepEqual(w.raw(east, lifecycle.ScopeGlobal), before) {
		t.Errorf("report mode wrote %d times; the stale item changed: %v", w.writes()-writes, !reflect.DeepEqual(w.raw(east, lifecycle.ScopeGlobal), before))
	}
	if len(d.probes()) != 0 || len(d.deletes()) != 0 || len(r.Did) != 0 {
		t.Errorf("probed %v, deleted %v, did %v", d.probes(), d.deletes(), r.Did)
	}
	if len(r.Warnings) != 0 {
		t.Errorf("warnings %v", r.Warnings)
	}
}

// TestAccountWideLeaseReap: reap mode resumes the stale account-wide lease
// over every row of the footprint, or, when one row anywhere would keep it
// from finishing, claims nothing. The control region's table, which holds the
// lease, is closed last, and kept while the lease is left.
func TestAccountWideLeaseReap(t *testing.T) {
	t.Run("every row deletable and probed: resumed, all deleted, finished, the tables closed in order", func(t *testing.T) {
		w, d, n := accountWide(t)
		var at []string
		d.del = func(_ context.Context, res footprint.Resource) error {
			it, ok := w.item(lifecycle.ScopeGlobal)
			held := ok && it.Lease != nil && it.Lease.Owner == "cli"
			at = append(at, fmt.Sprintf("%s table=%q lease=%v", res.ARN, w.fakes[east].Status(lifecycle.TableName), held))
			return nil
		}
		r := lastmile.Run(ctx, w.opts(reap(d), accountWideLease))

		want := []string{
			"close-table " + west + " " + west + " " + lifecycle.TableName,
			"resume-teardown global global " + globalKey,
			"delete global global " + awRole,
			"delete global " + east + " " + awEastSG,
			"delete global " + west + " " + awWestQ,
			"delete global " + west + " " + awWestSG,
			"delete global " + eu + " " + awEUSG,
			"close-table global " + east + " " + lifecycle.TableName,
		}
		if got := seq(r.Did, lastmile.KindResumeTeardown, lastmile.KindDelete, lastmile.KindCloseTable); !reflect.DeepEqual(got, want) {
			t.Fatalf("did\n %v\nwant\n %v\nnotes %v; warnings %v", got, want, r.Notes, r.Warnings)
		}
		if got := d.deletes(); !reflect.DeepEqual(got, awAll) {
			t.Errorf("deleted %v", got)
		}
		if got := d.probes(); !reflect.DeepEqual(got, awAll) {
			t.Errorf("probed %v, want each delete once, before the claim", got)
		}
		// Each delete under the global lease, the control region's table
		// still there.
		for i, s := range at {
			if want := awAll[i] + ` table="ACTIVE" lease=true`; s != want {
				t.Errorf("at delete %d: %s, want %s", i, s, want)
			}
		}
		// One plan: each row read twice, by the plan and by the reap.
		for _, arn := range awAll {
			if got := n.get()[arn]; got != 2 {
				t.Errorf("%s described %d times, want 2", arn, got)
			}
		}
		if _, ok := w.item(lifecycle.ScopeGlobal); ok {
			t.Error("the account-wide lease's item is still there: not finished")
		}
		if w.fakes[east].Status(lifecycle.TableName) != "" || w.fakes[west].Status(lifecycle.TableName) != "" {
			t.Errorf("tables left: east %q, west %q", w.fakes[east].Status(lifecycle.TableName), w.fakes[west].Status(lifecycle.TableName))
		}
		if len(r.WouldDo) != 0 || len(r.Warnings) != 0 {
			t.Errorf("would %v, warnings %v", r.WouldDo, r.Warnings)
		}
	})

	// Each case's would is the plan the resume reports not taken: every row
	// a reap would delete, in every region, in the global scope.
	notInUse := []string{awRole, awEastSG, awWestQ, awEUSG}
	notTaken := []struct {
		name   string
		mod    func(w *world, d *reaper)
		why    string
		probed []string
		would  []string
	}{
		{"a regional row in use: not claimed", func(w *world, _ *reaper) { setClass(w, awWestSG, footprint.ClassActive) },
			"would not finish: AWS::EC2::SecurityGroup " + awWestSG + " (refused: in use", nil, notInUse},
		{"a regional row whose delete cannot be probed (ErrNoProbe): not claimed", func(_ *world, d *reaper) { d.can = noProbe(awWestQ) },
			"cannot tell whether it may delete AWS::SQS::Queue " + awWestQ + ": " + footprint.ErrNoProbe.Error(), []string{awRole, awEastSG, awWestQ}, awAll},
		{"a regional row it may not delete: not claimed", func(_ *world, d *reaper) {
			d.can = func(r footprint.Resource) error {
				if r.ARN == awEUSG {
					return denied("ec2:DeleteSecurityGroup")
				}
				return nil
			}
		}, "may not delete AWS::EC2::SecurityGroup " + awEUSG, awAll, awAll},
		{"a footprint with warnings: not claimed", func(w *world, _ *reaper) { w.report.Warnings = []string{"ap-south-1 unreachable"} },
			"the footprint is incomplete: ap-south-1 unreachable", nil, awAll},
	}
	for _, c := range notTaken {
		t.Run(c.name, func(t *testing.T) {
			w, d, _ := accountWide(t)
			c.mod(w, d)
			before := w.raw(east, lifecycle.ScopeGlobal)
			r := lastmile.Run(ctx, w.opts(reap(d), accountWideLease))

			if !reflect.DeepEqual(w.raw(east, lifecycle.ScopeGlobal), before) {
				t.Errorf("the stale item changed: claimed\n before %v\n after  %v", before, w.raw(east, lifecycle.ScopeGlobal))
			}
			if len(d.deletes()) != 0 || len(seq(r.Did, lastmile.KindResumeTeardown, lastmile.KindDelete)) != 0 {
				t.Errorf("deleted %v, did %v", d.deletes(), r.Did)
			}
			if !reflect.DeepEqual(kinds(r.WouldDo)[lastmile.KindResumeTeardown], []string{globalKey}) ||
				!hasAction(r.WouldDo, lastmile.KindResumeTeardown, "not taken: ") || !hasAction(r.WouldDo, lastmile.KindResumeTeardown, c.why) {
				t.Errorf("would %v, want the resume not taken: ...%s...", r.WouldDo, c.why)
			}
			if got := d.probes(); !reflect.DeepEqual(got, c.probed) {
				t.Errorf("probed %v, want %v", got, c.probed)
			}
			if got := kinds(r.WouldDo)[lastmile.KindDelete]; !reflect.DeepEqual(got, c.would) {
				t.Errorf("would delete %v, want %v (not taken)", got, c.would)
			}
			for _, a := range r.WouldDo {
				if a.Kind == lastmile.KindDelete && (a.Scope != lifecycle.ScopeGlobal || !hasAction([]lastmile.Action{a}, lastmile.KindDelete, "not taken: ")) {
					t.Errorf("would %+v, want it in the global scope, not taken", a)
				}
			}
			// The control region's table holds the stale lease: kept.
			if w.fakes[east].Status(lifecycle.TableName) == "" || !has(r.Notes, lifecycle.TableName+" in "+east+" holds 1 tool item(s); kept") {
				t.Errorf("east table %q; notes %v", w.fakes[east].Status(lifecycle.TableName), r.Notes)
			}
		})
	}

	t.Run("a regional row refused at the delete: the rest deleted, suspended, the control region's table kept", func(t *testing.T) {
		w, d, _ := accountWide(t)
		d.del = func(_ context.Context, res footprint.Resource) error {
			if res.ARN == awWestSG {
				return footprint.Refuse("in use: a network interface")
			}
			return nil
		}
		r := lastmile.Run(ctx, w.opts(reap(d), accountWideLease))
		if got, want := d.deletes(), []string{awRole, awEastSG, awWestQ, awEUSG}; !reflect.DeepEqual(got, want) {
			t.Errorf("deleted %v, want %v", got, want)
		}
		it, ok := w.item(lifecycle.ScopeGlobal)
		if !ok || it.State != lifecycle.StateIdle || !it.Incomplete || it.Lease != nil {
			t.Fatalf("item %+v; want IDLE, incomplete, no lease", it)
		}
		if !has(r.Notes, "lease suspended") || !has(r.Notes, "global: "+awWestSG+": refused (at the delete: in use: a network interface)") {
			t.Errorf("notes %v", r.Notes)
		}
		if got, want := seq(r.Did, lastmile.KindCloseTable), []string{"close-table " + west + " " + west + " " + lifecycle.TableName}; !reflect.DeepEqual(got, want) {
			t.Errorf("closed %v, want only %v", got, want)
		}
		if w.fakes[east].Status(lifecycle.TableName) == "" {
			t.Error("the control region's table closed while the lease is left")
		}
		w.creatorDoesNotWait(lifecycle.ScopeGlobal)
	})
}

// TestAccountWideLeaseIdle: with FullVisibility, the idle check is the global
// scope's alone, and its teardown, reported and done, plans every row. No
// region's scope reads Activity, observes or claims.
func TestAccountWideLeaseIdle(t *testing.T) {
	w := newWorld(t)
	w.report.Resources = accountWideRows()
	if err := w.backend.MarkActive(ctx, tool, lifecycle.ScopeGlobal); err != nil {
		t.Fatal(err)
	}
	w.advance(lifecycle.DefaultMarkBound + time.Hour) // its creator is long done
	d := newReaper(w)
	var mu sync.Mutex
	var read []string
	opts := func(mode lastmile.Mode) lastmile.Options {
		return w.opts(reap(d), accountWideLease, func(o *lastmile.Options) {
			o.Mode, o.FullVisibility, o.MinInterval = mode, true, time.Minute
			o.Activity = func(_ context.Context, sc string) (bool, error) {
				mu.Lock()
				defer mu.Unlock()
				read = append(read, sc)
				return false, nil
			}
		})
	}
	activity := func() []string {
		mu.Lock()
		defer mu.Unlock()
		out := read
		read = nil
		return out
	}
	noRegionalItem := func() {
		t.Helper()
		for _, sc := range []string{east, west} {
			if _, ok := w.item(sc); ok {
				t.Errorf("%s's scope made an item of its own", sc)
			}
		}
	}

	// The first reap run's idle Observe starts the grace, in the global
	// scope only.
	r := lastmile.Run(ctx, opts(lastmile.ModeReap))
	if it, _ := w.item(lifecycle.ScopeGlobal); it.State != lifecycle.StateIdle {
		t.Fatalf("global item %+v; want IDLE: notes %v, warnings %v", it, r.Notes, r.Warnings)
	}
	if got := activity(); !reflect.DeepEqual(got, []string{lifecycle.ScopeGlobal}) {
		t.Errorf("Activity read for %v, want the global scope alone", got)
	}
	noRegionalItem()
	w.advance(grace + time.Minute)

	// Report mode: the idle teardown, over every row.
	writes := w.writes()
	r = lastmile.Run(ctx, opts(lastmile.ModeReport))
	wantWould := []string{
		"idle-teardown global global " + globalKey,
		"delete global global " + awRole,
		"delete global " + east + " " + awEastSG,
		"delete global " + west + " " + awWestQ,
		"delete global " + west + " " + awWestSG,
		"delete global " + eu + " " + awEUSG,
	}
	if got := seq(r.WouldDo, lastmile.KindIdleTeardown, lastmile.KindDelete); !reflect.DeepEqual(got, wantWould) {
		t.Errorf("report would\n %v\nwant\n %v\nnotes %v", got, wantWould, r.Notes)
	}
	if w.writes() != writes || len(d.deletes()) != 0 {
		t.Errorf("report mode: %d writes, deleted %v", w.writes()-writes, d.deletes())
	}
	if got := activity(); !reflect.DeepEqual(got, []string{lifecycle.ScopeGlobal}) {
		t.Errorf("report: Activity read for %v", got)
	}
	w.advance(time.Minute)

	// Reap mode: claimed, Activity read again under the lease, every row
	// deleted, finished.
	r = lastmile.Run(ctx, opts(lastmile.ModeReap))
	if got := d.deletes(); !reflect.DeepEqual(got, awAll) {
		t.Errorf("deleted %v; notes %v; warnings %v", got, r.Notes, r.Warnings)
	}
	if got := seq(r.Did, lastmile.KindIdleTeardown, lastmile.KindDelete); !reflect.DeepEqual(got, wantWould) {
		t.Errorf("reap did\n %v\nwant\n %v", got, wantWould)
	}
	if got := activity(); !reflect.DeepEqual(got, []string{lifecycle.ScopeGlobal, lifecycle.ScopeGlobal}) {
		t.Errorf("reap: Activity read for %v, want the global scope before the claim and under the lease", got)
	}
	if _, ok := w.item(lifecycle.ScopeGlobal); ok {
		t.Error("the global item is still there: not finished")
	}
	noRegionalItem()
}

// TestAccountWideLeaseRegionsPlanNothing: a region's scope of a tool with an
// account-wide lease resumes, plans and judges idle nothing of its own, so
// nothing is planned twice. A stale regional lease, which such a tool never
// takes, is reported and left alone.
func TestAccountWideLeaseRegionsPlanNothing(t *testing.T) {
	for _, mode := range []lastmile.Mode{lastmile.ModeReport, lastmile.ModeReap} {
		t.Run(string(mode), func(t *testing.T) {
			w, d, n := accountWide(t)
			w.claim(west) // a regional lease, gone stale
			w.advance(lifecycle.DefaultStaleAfter + time.Minute)
			beforeWest := w.raw(west, west)
			var mu sync.Mutex
			var read []string
			r := lastmile.Run(ctx, w.opts(reap(d), accountWideLease, func(o *lastmile.Options) {
				o.Mode, o.FullVisibility = mode, true
				o.Activity = func(_ context.Context, sc string) (bool, error) {
					mu.Lock()
					defer mu.Unlock()
					read = append(read, sc)
					return false, nil
				}
			}))

			if got := kinds(append(append([]lastmile.Action(nil), r.WouldDo...), r.Did...))[lastmile.KindResumeTeardown]; !reflect.DeepEqual(got, []string{globalKey}) {
				t.Errorf("resumed %v, want the global lease alone; notes %v", got, r.Notes)
			}
			if !has(r.Notes, lifecycle.ItemKey(tool, west)+": lease held by backstop went stale") ||
				!has(r.Notes, "left alone: lagotto's teardown lease is account-wide: the global scope plans this region's rows (AccountWideLease)") {
				t.Errorf("the regional lease is not left alone with a note: %v", r.Notes)
			}
			if !reflect.DeepEqual(w.raw(west, west), beforeWest) {
				t.Error("the regional stale item changed")
			}
			// Each row planned once, in the global scope.
			all := deletesIn(r.WouldDo)
			if mode == lastmile.ModeReap {
				all = deletesIn(r.Did)
			}
			seen := map[string]bool{}
			for _, s := range all {
				if seen[s] {
					t.Errorf("planned twice: %s", s)
				}
				seen[s] = true
			}
			if len(all) != len(awAll) {
				t.Errorf("planned %v, want each of %v once", all, awAll)
			}
			perRow := 1
			if mode == lastmile.ModeReap {
				perRow = 2 // the plan, then the reap
			}
			for _, arn := range awAll {
				if got := n.get()[arn]; got != perRow {
					t.Errorf("%s described %d times, want %d", arn, got, perRow)
				}
			}
			mu.Lock()
			defer mu.Unlock()
			for _, sc := range read {
				if sc != lifecycle.ScopeGlobal {
					t.Errorf("Activity read for %s", sc)
				}
			}
		})
	}
}

// TestAccountWideLeaseNeedsAControlRegion: without a ControlRegion there is
// no global scope to hold the account-wide lease: a warning says so, and no
// region's scope tears anything down in its stead.
func TestAccountWideLeaseNeedsAControlRegion(t *testing.T) {
	w, d, _ := accountWide(t)
	w.claim(west)
	w.advance(lifecycle.DefaultStaleAfter + time.Minute)
	beforeWest := w.raw(west, west)
	noControl, err := lifecycle.New(lifecycle.Options{
		DynamoDB: func(r string) (lifecycle.API, error) { return w.fakes[r], nil },
		Owner:    "cli", Now: w.clock,
	})
	if err != nil {
		t.Fatal(err)
	}
	r := lastmile.Run(ctx, w.opts(reap(d), accountWideLease, func(o *lastmile.Options) { o.Lifecycle = noControl }))
	if !has(r.Warnings, "lagotto's account-wide lease not checked (AccountWideLease): the lifecycle Client has no ControlRegion") {
		t.Errorf("warnings %v", r.Warnings)
	}
	if has(r.Notes, "global scope skipped") {
		t.Errorf("a note where a warning is due: %v", r.Notes)
	}
	if len(d.deletes()) != 0 || len(seq(r.Did, lastmile.KindResumeTeardown, lastmile.KindDelete)) != 0 || !reflect.DeepEqual(w.raw(west, west), beforeWest) {
		t.Errorf("deleted %v, did %v", d.deletes(), r.Did)
	}
	if !has(r.Notes, "left alone: lagotto's teardown lease is account-wide") {
		t.Errorf("notes %v", r.Notes)
	}
}
