package lastmile_test

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/spore-host/libs/footprint"
	"github.com/spore-host/libs/lastmile"
	"github.com/spore-host/libs/lifecycle"
	"github.com/spore-host/libs/tags"
)

// The control region's table holds the global lease the residue is removed
// under, so it is judged once, in the global scope, after the residue
// (libs#116), and kept while the tool's residue is left.

// seq is the actions of the given kinds, in order, as "kind scope region
// target".
func seq(as []lastmile.Action, ks ...lastmile.Kind) []string {
	var out []string
	for _, a := range as {
		for _, k := range ks {
			if a.Kind == k {
				out = append(out, fmt.Sprintf("%s %s %s %s", a.Kind, a.Scope, a.Region, a.Target))
			}
		}
	}
	return out
}

// singleTool is an account where lagotto is the only tool: every lagotto
// item is gone, the control region's table is there and empty, and the
// shared invoke role is left.
func singleTool(t *testing.T) (*world, *reaper) {
	t.Helper()
	w := newWorld(t)
	w.finish(east) // east's table is left empty
	w.report.Resources = append(w.report.Resources, invokeRole())
	return w, newReaper(w)
}

func withResidue(o *lastmile.Options) { o.Residue = []footprint.Resource{invokeRole()} }

func TestControlTableAfterResidue(t *testing.T) {
	wantOrder := []string{
		"delete global global " + invokeRole().ARN,
		"close-table global " + east + " " + lifecycle.TableName,
	}

	t.Run("single tool: the residue under the global lease, then the table", func(t *testing.T) {
		w, d := singleTool(t)
		// At the delete the table is there and the global lease held.
		var at []string
		d.del = func(context.Context, footprint.Resource) error {
			it, ok := w.item(lifecycle.ScopeGlobal)
			at = append(at, fmt.Sprintf("table=%q lease=%v", w.fakes[east].Status(lifecycle.TableName), ok && it.Lease != nil))
			return nil
		}
		r := lastmile.Run(ctx, w.opts(reap(d), withResidue))
		if got := d.deletes(); !reflect.DeepEqual(got, []string{invokeRole().ARN}) {
			t.Fatalf("deleted %v; notes %v; warnings %v", got, r.Notes, r.Warnings)
		}
		if !reflect.DeepEqual(at, []string{`table="ACTIVE" lease=true`}) {
			t.Errorf("at the delete: %v", at)
		}
		if got := seq(r.Did, lastmile.KindDelete, lastmile.KindCloseTable); !reflect.DeepEqual(got, wantOrder) {
			t.Errorf("did %v, want %v", got, wantOrder)
		}
		if w.fakes[east].Status(lifecycle.TableName) != "" || len(w.fakes[east].Deletions()) != 1 {
			t.Errorf("east table %q, deletions %v", w.fakes[east].Status(lifecycle.TableName), w.fakes[east].Deletions())
		}
		if n := r.Notice(); !strings.Contains(n, "lagotto-invoke") || !strings.Contains(n, lifecycle.TableName+" ("+east+")") {
			t.Errorf("notice %q", n)
		}
		if len(r.Warnings) != 0 {
			t.Errorf("warnings %v", r.Warnings)
		}
	})

	t.Run("report mode reports the same close, at the same point", func(t *testing.T) {
		w, d := singleTool(t)
		writes := w.writes()
		r := lastmile.Run(ctx, w.opts(func(o *lastmile.Options) { o.Deleter = d }, withResidue))
		if got := seq(r.WouldDo, lastmile.KindDelete, lastmile.KindCloseTable); !reflect.DeepEqual(got, wantOrder) {
			t.Errorf("would %v, want %v", got, wantOrder)
		}
		if w.writes() != writes || len(d.deletes()) != 0 {
			t.Errorf("report mode: %d writes, deleted %v", w.writes()-writes, d.deletes())
		}

		// And reap mode, from the same state, does exactly that.
		w2, d2 := singleTool(t)
		r2 := lastmile.Run(ctx, w2.opts(reap(d2), withResidue))
		if got, want := seq(r2.Did, lastmile.KindDelete, lastmile.KindCloseTable), seq(r.WouldDo, lastmile.KindDelete, lastmile.KindCloseTable); !reflect.DeepEqual(got, want) {
			t.Errorf("reap did %v; report would %v", got, want)
		}
	})

	t.Run("two tools: the table of another tool's item is kept", func(t *testing.T) {
		w, d := singleTool(t)
		if err := w.backend.MarkActive(ctx, tags.ToolSpawn, east); err != nil {
			t.Fatal(err)
		}
		r := lastmile.Run(ctx, w.opts(reap(d), withResidue))
		if got := seq(r.Did, lastmile.KindDelete, lastmile.KindCloseTable); !reflect.DeepEqual(got, wantOrder[:1]) {
			t.Errorf("did %v, want %v", got, wantOrder[:1])
		}
		if w.fakes[east].Status(lifecycle.TableName) == "" {
			t.Error("closed a table spawn still uses")
		}
		if !has(r.Notes, lifecycle.TableName+" in "+east+" holds 1 tool item(s); kept") {
			t.Errorf("notes %v", r.Notes)
		}
	})

	t.Run("control region not in Regions: judged in the global scope", func(t *testing.T) {
		w, d := singleTool(t)
		r := lastmile.Run(ctx, w.opts(reap(d), withResidue, func(o *lastmile.Options) { o.Regions = []string{west} }))
		if got := seq(r.Did, lastmile.KindDelete, lastmile.KindCloseTable); !reflect.DeepEqual(got, wantOrder) {
			t.Errorf("did %v, want %v; notes %v; warnings %v", got, wantOrder, r.Notes, r.Warnings)
		}
	})

	t.Run("no ControlRegion: no global scope, each table in its own scope", func(t *testing.T) {
		w, d := singleTool(t)
		c, err := lifecycle.New(lifecycle.Options{DynamoDB: func(r string) (lifecycle.API, error) { return w.fakes[r], nil }, Now: w.clock, Owner: "cli"})
		if err != nil {
			t.Fatal(err)
		}
		r := lastmile.Run(ctx, w.opts(reap(d), withResidue, func(o *lastmile.Options) { o.Lifecycle = c }))
		want := []string{"close-table " + east + " " + east + " " + lifecycle.TableName}
		if got := seq(r.Did, lastmile.KindDelete, lastmile.KindCloseTable); !reflect.DeepEqual(got, want) {
			t.Errorf("did %v, want %v", got, want)
		}
		if !has(r.Warnings, "residue not judged") || len(d.deletes()) != 0 {
			t.Errorf("warnings %v, deleted %v", r.Warnings, d.deletes())
		}
	})

	// A run that stops after the control region's own scope, before the
	// global one, leaves the table: its residue is not judged yet.
	stopped := map[string]func(w *world) (context.Context, func(*lastmile.Options)){
		"budget": func(w *world) (context.Context, func(*lastmile.Options)) {
			w.fakes[west].Hook = func(ctx context.Context, _ string) { <-ctx.Done() }
			return ctx, func(o *lastmile.Options) { o.Budget = 500 * time.Millisecond }
		},
		"cancelled": func(w *world) (context.Context, func(*lastmile.Options)) {
			c, cancel := context.WithCancel(ctx)
			t.Cleanup(cancel)
			w.fakes[west].Hook = func(ctx context.Context, _ string) { cancel(); <-ctx.Done() }
			return c, func(*lastmile.Options) {}
		},
	}
	for name, stop := range stopped {
		t.Run(name+" before the global scope: the table is left", func(t *testing.T) {
			w, d := singleTool(t)
			c, mod := stop(w)
			r := lastmile.Run(c, w.opts(reap(d), withResidue, mod))
			if w.fakes[east].Status(lifecycle.TableName) == "" || len(w.fakes[east].Deletions()) != 0 {
				t.Errorf("east table closed before the residue was judged: did %v", r.Did)
			}
			if len(d.deletes()) != 0 || len(r.Did) != 0 {
				t.Errorf("deleted %v, did %v", d.deletes(), r.Did)
			}
			if w.fakes[east].Item(lifecycle.TableName, lifecycle.SentinelKey) != nil {
				t.Error("a sentinel is left")
			}
		})
	}
}

// TestControlTableKeptWhileResidueIsLeft: the control region's table is the
// only place the residue's lease can be taken, and the last mile never makes
// one, so a run that leaves the residue leaves the table too.
func TestControlTableKeptWhileResidueIsLeft(t *testing.T) {
	kept := "kept: lagotto's residue is left"
	cases := []struct {
		name   string
		mod    func(w *world, d *reaper)
		reason string
	}{
		{"the residue in use", func(w *world, _ *reaper) {
			for i := range w.report.Resources {
				if w.report.Resources[i].ARN == invokeRole().ARN {
					w.report.Resources[i].Class = footprint.ClassActive
				}
			}
		}, "refused"},
		{"may not delete the residue", func(_ *world, d *reaper) {
			d.can = func(footprint.Resource) error { return denied("iam:DeleteRole") }
		}, "not taken"},
		{"the residue's delete fails", func(_ *world, d *reaper) {
			d.del = func(context.Context, footprint.Resource) error { return ddbErr("ServiceFailure") }
		}, "failed"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w, d := singleTool(t)
			c.mod(w, d)
			r := lastmile.Run(ctx, w.opts(reap(d), withResidue))
			if w.fakes[east].Status(lifecycle.TableName) == "" || len(seq(r.Did, lastmile.KindCloseTable)) != 0 {
				t.Fatalf("east table closed with the residue left: did %v; notes %v", r.Did, r.Notes)
			}
			if !has(r.Notes, kept) || !has(r.Notes, c.reason) {
				t.Errorf("notes %v, want %q (%s)", r.Notes, kept, c.reason)
			}
			if _, ok := w.item(lifecycle.ScopeGlobal); ok {
				t.Error("the residue's fence is left")
			}
			w.creatorDoesNotWait(lifecycle.ScopeGlobal)
		})
	}

	t.Run("report mode: the residue in use, no close reported", func(t *testing.T) {
		w, d := singleTool(t)
		cases[0].mod(w, d)
		r := lastmile.Run(ctx, w.opts(func(o *lastmile.Options) { o.Deleter = d }, withResidue))
		if got := seq(r.WouldDo, lastmile.KindCloseTable); len(got) != 0 {
			t.Errorf("would %v", got)
		}
		if !has(r.Notes, kept) {
			t.Errorf("notes %v", r.Notes)
		}
	})

	t.Run("report mode: the residue cannot be planned, no close reported", func(t *testing.T) {
		w, d := singleTool(t)
		twice := func(o *lastmile.Options) { o.Residue = []footprint.Resource{invokeRole(), invokeRole()} }
		r := lastmile.Run(ctx, w.opts(func(o *lastmile.Options) { o.Deleter = d }, twice))
		if got := seq(r.WouldDo, lastmile.KindCloseTable); len(got) != 0 {
			t.Errorf("would %v", got)
		}
		if !has(r.Notes, kept) || !has(r.Notes, "its plan could not be made") {
			t.Errorf("notes %v", r.Notes)
		}
	})

	t.Run("an item of the tool left in another region: kept", func(t *testing.T) {
		w, d := singleTool(t)
		if err := w.backend.MarkActive(ctx, tool, west); err != nil {
			t.Fatal(err)
		}
		r := lastmile.Run(ctx, w.opts(reap(d), withResidue))
		if w.fakes[east].Status(lifecycle.TableName) == "" {
			t.Fatalf("east table closed while the residue waits on %s: did %v", lifecycle.ItemKey(tool, west), r.Did)
		}
		if !has(r.Notes, kept) || !has(r.Notes, lifecycle.ItemKey(tool, west)+" remains") {
			t.Errorf("notes %v", r.Notes)
		}
	})

	t.Run("the residue already gone: closed", func(t *testing.T) {
		w, d := singleTool(t)
		w.report.Resources = w.report.Resources[:len(w.report.Resources)-1]
		r := lastmile.Run(ctx, w.opts(reap(d), withResidue))
		want := []string{"close-table global " + east + " " + lifecycle.TableName}
		if got := seq(r.Did, lastmile.KindDelete, lastmile.KindCloseTable); !reflect.DeepEqual(got, want) {
			t.Errorf("did %v, want %v; notes %v", got, want, r.Notes)
		}
	})

	t.Run("no residue listed: closed in the global scope", func(t *testing.T) {
		w, d := singleTool(t)
		r := lastmile.Run(ctx, w.opts(reap(d)))
		want := []string{"close-table global " + east + " " + lifecycle.TableName}
		if got := seq(r.Did, lastmile.KindDelete, lastmile.KindCloseTable); !reflect.DeepEqual(got, want) {
			t.Errorf("did %v, want %v", got, want)
		}
	})
}
