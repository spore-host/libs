package lastmile_test

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"github.com/spore-host/libs/footprint"
	"github.com/spore-host/libs/lastmile"
	"github.com/spore-host/libs/lifecycle"
	"github.com/spore-host/libs/tags"
)

// A tool that leaves residue behind its global item's Finish writes a
// residue marker (libs#118), which keeps the control region's table, and so
// the global lease, for the tool's last mile: it clears the marker under
// that lease once the residue is gone, before the table check.

var markerKey = lifecycle.ResidueKey(tool)

// markResidue writes tool's residue marker, as a self-removal that left
// residue would.
func (w *world) markResidue(t tags.Tool) {
	w.t.Helper()
	if err := w.client("self-removal").MarkResidue(ctx, t, []string{invokeRole().ARN}); err != nil {
		w.t.Fatal(err)
	}
}

// marker is tool's residue marker in the control region's table, raw (nil
// for none).
func (w *world) marker() map[string]types.AttributeValue {
	return w.fakes[east].Item(lifecycle.TableName, markerKey)
}

// markerWrite is which of the marker's writes in is: "probe"
// (ProbeClearResidue), "clear" (Lease.ClearResidue), or "".
func markerWrite(op string, in any) string {
	tx, ok := in.(*dynamodb.TransactWriteItemsInput)
	if op != "TransactWriteItems" || !ok {
		return ""
	}
	kind := ""
	for _, it := range tx.TransactItems {
		if it.Delete == nil {
			continue
		}
		if pk, ok := it.Delete.Key["pk"].(*types.AttributeValueMemberS); ok && pk.Value == markerKey {
			kind = "clear"
			if aws.ToString(it.Delete.ConditionExpression) == impossibleCond {
				kind = "probe"
			}
		}
	}
	return kind
}

// onMarker calls f on each of the control region's marker writes of kind,
// and fails it with f's error.
func (w *world) onMarker(kind string, f func() error) {
	w.fakes[east].Err = func(op string, in any) error {
		if markerWrite(op, in) == kind {
			return f()
		}
		return nil
	}
}

// clearIn is the marker's clear in as, or nil.
func clearIn(as []lastmile.Action) *lastmile.Action {
	for i := range as {
		if as[i].Kind == lastmile.KindClearResidueMarker {
			return &as[i]
		}
	}
	return nil
}

func TestLastMileClearsTheResidueMarker(t *testing.T) {
	clear := "clear-residue-marker global " + east + " " + markerKey
	closeTable := "close-table global " + east + " " + lifecycle.TableName
	order := func(as []lastmile.Action) []string {
		return seq(as, lastmile.KindDelete, lastmile.KindClearResidueMarker, lastmile.KindCloseTable)
	}

	t.Run("the residue deleted, then the marker cleared under the lease, then the table closed", func(t *testing.T) {
		w, d := singleTool(t)
		w.markResidue(tool)
		var at []string
		w.onMarker("clear", func() error {
			it, ok := w.item(lifecycle.ScopeGlobal)
			at = append(at, fmt.Sprintf("lease=%v deleted=%v", ok && it.Lease != nil, d.deletes()))
			return nil
		})
		r := lastmile.Run(ctx, w.opts(reap(d), withResidue))
		want := []string{"delete global global " + invokeRole().ARN, clear, closeTable}
		if got := order(r.Did); !reflect.DeepEqual(got, want) {
			t.Fatalf("did %v, want %v; notes %v; warnings %v", got, want, r.Notes, r.Warnings)
		}
		if want := []string{fmt.Sprintf("lease=true deleted=%v", []string{invokeRole().ARN})}; !reflect.DeepEqual(at, want) {
			t.Errorf("at the clear: %v, want %v", at, want)
		}
		if w.fakes[east].Status(lifecycle.TableName) != "" || len(r.Warnings) != 0 {
			t.Errorf("table %q; warnings %v", w.fakes[east].Status(lifecycle.TableName), r.Warnings)
		}
		// The marker is bookkeeping, not a resource: the notice leaves it out.
		if n := r.Notice(); strings.Contains(n, "residue#") || !strings.Contains(n, "lagotto-invoke") {
			t.Errorf("notice %q", n)
		}
	})

	t.Run("the residue already gone: the lease taken for the marker alone", func(t *testing.T) {
		w, d := singleTool(t)
		w.report.Resources = w.report.Resources[:len(w.report.Resources)-1]
		w.markResidue(tool)
		// Under the lease the residue is read again, and nothing deleted.
		var reads []string
		d.describe = func(r footprint.Resource) {
			if r.ARN == invokeRole().ARN {
				it, ok := w.item(lifecycle.ScopeGlobal)
				reads = append(reads, fmt.Sprintf("lease=%v", ok && it.Lease != nil))
			}
		}
		r := lastmile.Run(ctx, w.opts(reap(d), withResidue))
		if got, want := order(r.Did), []string{clear, closeTable}; !reflect.DeepEqual(got, want) {
			t.Fatalf("did %v, want %v; notes %v; warnings %v", got, want, r.Notes, r.Warnings)
		}
		if !reflect.DeepEqual(reads, []string{"lease=false", "lease=true"}) || len(d.deletes()) != 0 {
			t.Errorf("reads of the residue %v; deleted %v", reads, d.deletes())
		}
		if !has(r.Notes, "lease finished: the residue is gone") || len(r.Warnings) != 0 {
			t.Errorf("notes %v; warnings %v", r.Notes, r.Warnings)
		}
		if r.Notice() != lastmile.NoticeLine(tool, grace, []string{lifecycle.TableName + " (" + east + ")"}) {
			t.Errorf("notice %q", r.Notice())
		}
	})

	t.Run("report mode reports the clear before the close, and reap does that", func(t *testing.T) {
		for name, gone := range map[string]bool{"the residue left": false, "the residue gone": true} {
			t.Run(name, func(t *testing.T) {
				setup := func() (*world, *reaper) {
					w, d := singleTool(t)
					if gone {
						w.report.Resources = w.report.Resources[:len(w.report.Resources)-1]
					}
					w.markResidue(tool)
					return w, d
				}
				w, d := setup()
				writes := w.writes()
				r := lastmile.Run(ctx, w.opts(func(o *lastmile.Options) { o.Deleter = d }, withResidue))
				want := []string{"delete global global " + invokeRole().ARN, clear, closeTable}
				if gone {
					want = want[1:]
				}
				if got := order(r.WouldDo); !reflect.DeepEqual(got, want) {
					t.Errorf("would %v, want %v; notes %v", got, want, r.Notes)
				}
				if w.writes() != writes || w.marker() == nil || len(r.Did) != 0 {
					t.Errorf("report mode: %d writes, marker %v, did %v", w.writes()-writes, w.marker(), r.Did)
				}

				w2, d2 := setup()
				r2 := lastmile.Run(ctx, w2.opts(reap(d2), withResidue))
				if got := order(r2.Did); !reflect.DeepEqual(got, want) {
					t.Errorf("reap did %v; report would %v; notes %v; warnings %v", got, want, r2.Notes, r2.Warnings)
				}
			})
		}
	})

	t.Run("report mode: the clear reported, the table of another tool's item kept", func(t *testing.T) {
		w, d := singleTool(t)
		w.markResidue(tool)
		if err := w.backend.MarkActive(ctx, tags.ToolSpawn, east); err != nil {
			t.Fatal(err)
		}
		r := lastmile.Run(ctx, w.opts(func(o *lastmile.Options) { o.Deleter = d }, withResidue))
		want := []string{"delete global global " + invokeRole().ARN, clear}
		if got := order(r.WouldDo); !reflect.DeepEqual(got, want) {
			t.Errorf("would %v, want %v", got, want)
		}
		if !has(r.Notes, lifecycle.TableName+" in "+east+" holds 1 tool item(s); kept") {
			t.Errorf("notes %v", r.Notes)
		}
	})

	t.Run("no marker: nothing to clear", func(t *testing.T) {
		w, d := singleTool(t)
		r := lastmile.Run(ctx, w.opts(reap(d), withResidue))
		want := []string{"delete global global " + invokeRole().ARN, closeTable}
		if got := order(r.Did); !reflect.DeepEqual(got, want) {
			t.Errorf("did %v, want %v", got, want)
		}
	})
}

// TestResidueMarkerKeepsTheTable: every way the marker is not cleared leaves
// it, and the table that holds it, with a note that says why.
func TestResidueMarkerKeepsTheTable(t *testing.T) {
	kept := func(t *testing.T, w *world, r lastmile.Result, why string) {
		t.Helper()
		if w.marker() == nil {
			t.Errorf("the marker is gone: did %v", r.Did)
		}
		if w.fakes[east].Status(lifecycle.TableName) == "" || len(seq(r.Did, lastmile.KindClearResidueMarker, lastmile.KindCloseTable)) != 0 {
			t.Errorf("did %v", r.Did)
		}
		if !has(append(r.Notes, r.Warnings...), why) {
			t.Errorf("notes %v; warnings %v; want %q", r.Notes, r.Warnings, why)
		}
	}
	tableKept := lifecycle.TableName + " in " + east + " kept: it holds the residue marker of lagotto"

	t.Run("the residue left", func(t *testing.T) {
		cases := map[string]func(*world, *reaper) string{
			"in use": func(w *world, _ *reaper) string {
				for i := range w.report.Resources {
					if w.report.Resources[i].ARN == invokeRole().ARN {
						w.report.Resources[i].Class = footprint.ClassActive
					}
				}
				return "residue marker " + markerKey + " kept: the residue is left (lagotto-invoke refused)"
			},
			"its delete fails": func(_ *world, d *reaper) string {
				d.del = func(context.Context, footprint.Resource) error { return ddbErr("ServiceFailure") }
				return "residue marker " + markerKey + " kept: the residue is left (lagotto-invoke failed)"
			},
		}
		for name, mod := range cases {
			t.Run(name, func(t *testing.T) {
				w, d := singleTool(t)
				w.markResidue(tool)
				why := mod(w, d)
				r := lastmile.Run(ctx, w.opts(reap(d), withResidue))
				kept(t, w, r, why)
				w.creatorDoesNotWait(lifecycle.ScopeGlobal)

				// Report mode reports no clear either.
				w2, d2 := singleTool(t)
				w2.markResidue(tool)
				mod(w2, d2)
				r2 := lastmile.Run(ctx, w2.opts(func(o *lastmile.Options) { o.Deleter = d2 }, withResidue))
				if name == "in use" {
					if got := seq(r2.WouldDo, lastmile.KindClearResidueMarker, lastmile.KindCloseTable); len(got) != 0 || !has(r2.Notes, why) {
						t.Errorf("report would %v; notes %v", got, r2.Notes)
					}
				}
			})
		}
	})

	t.Run("the residue back under the lease", func(t *testing.T) {
		w, d := singleTool(t)
		role := invokeRole()
		w.report.Resources = w.report.Resources[:len(w.report.Resources)-1]
		w.markResidue(tool)
		var once sync.Once
		d.describe = func(r footprint.Resource) {
			if it, ok := w.item(lifecycle.ScopeGlobal); r.ARN == role.ARN && ok && it.Lease != nil {
				once.Do(func() { w.report.Resources = append(w.report.Resources, role) })
			}
		}
		// A second step of the residue, gone for good, is not named.
		policy := res("arn:aws:iam::123456789012:policy/lagotto-invoke", "AWS::IAM::Policy", lifecycle.ScopeGlobal, "lagotto-invoke-policy", footprint.OwnershipTagged, footprint.ClassResidue)
		both := func(o *lastmile.Options) { o.Residue = []footprint.Resource{role, policy} }
		r := lastmile.Run(ctx, w.opts(reap(d), both))
		kept(t, w, r, "residue marker "+markerKey+" kept: the residue is back under the lease (lagotto-invoke would-delete)")
		if has(r.Notes, "lagotto-invoke-policy") {
			t.Errorf("notes %v name the step that is gone", r.Notes)
		}
		if len(d.deletes()) != 0 || !has(r.Notes, "lease finished: the residue is back") || !has(r.Notes, tableKept) {
			t.Errorf("deleted %v; notes %v", d.deletes(), r.Notes)
		}
		w.creatorDoesNotWait(lifecycle.ScopeGlobal)
	})

	t.Run("an item of the tool left", func(t *testing.T) {
		w, d := singleTool(t)
		w.markResidue(tool)
		if err := w.backend.MarkActive(ctx, tool, east); err != nil {
			t.Fatal(err)
		}
		r := lastmile.Run(ctx, w.opts(reap(d), withResidue))
		kept(t, w, r, lifecycle.TableName+" in "+east+" holds 1 tool item(s) and the residue marker of lagotto; kept")
		if len(d.deletes()) != 0 || !has(r.Notes, "residue kept: "+lifecycle.ItemKey(tool, east)+" remains") {
			t.Errorf("deleted %v; notes %v", d.deletes(), r.Notes)
		}
	})

	t.Run("no residue listed: the marker is not judged", func(t *testing.T) {
		w, d := singleTool(t)
		w.markResidue(tool)
		r := lastmile.Run(ctx, w.opts(reap(d)))
		kept(t, w, r, tableKept)
	})

	t.Run("written again since it was read", func(t *testing.T) {
		w, d := singleTool(t)
		w.markResidue(tool)
		d.del = func(context.Context, footprint.Resource) error {
			w.markResidue(tool) // a new self-removal, between the read and the clear
			return nil
		}
		r := lastmile.Run(ctx, w.opts(reap(d), withResidue))
		kept(t, w, r, "residue marker "+markerKey+" kept: it was written again since it was read")
		if !has(r.Notes, "lease finished: the residue is removed") || !has(r.Notes, tableKept) {
			t.Errorf("notes %v", r.Notes)
		}
		w.creatorDoesNotWait(lifecycle.ScopeGlobal)
	})

	t.Run("the lease taken over before the clear", func(t *testing.T) {
		w, d := singleTool(t)
		w.markResidue(tool)
		w.onMarker("clear", func() error {
			return &types.TransactionCanceledException{Message: aws.String("cancelled"), CancellationReasons: []types.CancellationReason{
				{Code: aws.String("ConditionalCheckFailed")}, {Code: aws.String("None")},
			}}
		})
		r := lastmile.Run(ctx, w.opts(reap(d), withResidue))
		kept(t, w, r, "residue marker "+markerKey+" kept: the global lease was taken over before it was cleared")
	})

	t.Run("the clear fails", func(t *testing.T) {
		w, d := singleTool(t)
		w.markResidue(tool)
		w.onMarker("clear", func() error { return ddbErr("InternalServerError") })
		r := lastmile.Run(ctx, w.opts(reap(d), withResidue))
		kept(t, w, r, "residue marker "+markerKey+" not cleared (")
		if !has(r.Notes, "lease finished: the residue is removed") {
			t.Errorf("notes %v", r.Notes)
		}
		w.creatorDoesNotWait(lifecycle.ScopeGlobal)
	})

	t.Run("may not clear it", func(t *testing.T) {
		for name, err := range map[string]error{
			"denied":      ddbErr("AccessDeniedException"),
			"cannot tell": ddbErr("InternalServerError"),
		} {
			why := map[string]string{"denied": "may not clear the residue marker", "cannot tell": "cannot tell whether it may clear the residue marker"}[name]
			t.Run(name+": the residue reaped, the marker left", func(t *testing.T) {
				w, d := singleTool(t)
				w.markResidue(tool)
				w.onMarker("probe", func() error { return err })
				r := lastmile.Run(ctx, w.opts(reap(d), withResidue))
				kept(t, w, r, "residue marker "+markerKey+": not cleared this run: "+why)
				if !reflect.DeepEqual(d.deletes(), []string{invokeRole().ARN}) {
					t.Errorf("deleted %v", d.deletes())
				}
			})
			t.Run(name+": with only the marker, no lease taken", func(t *testing.T) {
				w, d := singleTool(t)
				w.report.Resources = w.report.Resources[:len(w.report.Resources)-1]
				w.markResidue(tool)
				// Every write but a probe is counted: none is made.
				var writes []string
				w.fakes[east].Err = func(op string, in any) error {
					switch {
					case markerWrite(op, in) == "probe":
						return err
					case isWrite(op) && writeKind(op, in) != "probe":
						writes = append(writes, op)
					}
					return nil
				}
				r := lastmile.Run(ctx, w.opts(reap(d), withResidue))
				kept(t, w, r, "global: not claimed: "+why)
				if a := clearIn(r.WouldDo); a == nil || !strings.Contains(a.Detail, "not taken: "+why) {
					t.Errorf("would %v", r.WouldDo)
				}
				if _, ok := w.item(lifecycle.ScopeGlobal); ok || len(writes) != 0 {
					t.Errorf("a lease was taken for a marker it may not clear: writes %v", writes)
				}
			})
		}
	})

	t.Run("with only the marker, the finish check refuses the lease", func(t *testing.T) {
		w, d := singleTool(t)
		w.report.Resources = w.report.Resources[:len(w.report.Resources)-1]
		w.markResidue(tool)
		w.fakes[east].Err = func(op string, in any) error {
			if writeKind(op, in) == "probe" && markerWrite(op, in) == "" {
				return ddbErr("AccessDeniedException")
			}
			return nil
		}
		r := lastmile.Run(ctx, w.opts(reap(d), withResidue))
		kept(t, w, r, "global: not claimed: may not write the lease")
		if a := clearIn(r.WouldDo); a == nil || !strings.Contains(a.Detail, "not taken: may not write the lease") {
			t.Errorf("would %v", r.WouldDo)
		}
		if _, ok := w.item(lifecycle.ScopeGlobal); ok {
			t.Error("a lease was taken")
		}
	})

	t.Run("the marker cannot be read", func(t *testing.T) {
		w, d := singleTool(t)
		w.markResidue(tool)
		w.fakes[east].Err = func(op string, in any) error {
			if g, ok := in.(*dynamodb.GetItemInput); ok && op == "GetItem" {
				if pk, ok := g.Key["pk"].(*types.AttributeValueMemberS); ok && pk.Value == markerKey {
					return ddbErr("InternalServerError")
				}
			}
			return nil
		}
		r := lastmile.Run(ctx, w.opts(reap(d), withResidue))
		kept(t, w, r, "residue marker not judged: read "+markerKey)
		if !has(r.Notes, tableKept) {
			t.Errorf("notes %v", r.Notes)
		}
	})
}

// TestAnotherToolsResidueMarkerKeepsTheTable: a marker is any tool's, and
// only its tool clears it; every other tool's last mile keeps the table, and
// says whose marker keeps it.
func TestAnotherToolsResidueMarkerKeepsTheTable(t *testing.T) {
	cases := []struct {
		name  string
		setup func(w *world)
		note  string
	}{
		{"spawn's marker", func(w *world) { w.markResidue(tags.ToolSpawn) },
			lifecycle.TableName + " in " + east + " kept: it holds the residue marker of spawn: the tool's last mile clears it"},
		{"two tools' markers", func(w *world) { w.markResidue(tags.ToolSpawn); w.markResidue(tags.ToolCalque) },
			lifecycle.TableName + " in " + east + " kept: it holds the residue markers of calque, spawn"},
		{"spawn's marker and item", func(w *world) {
			w.markResidue(tags.ToolSpawn)
			if err := w.backend.MarkActive(ctx, tags.ToolSpawn, east); err != nil {
				w.t.Fatal(err)
			}
		}, lifecycle.TableName + " in " + east + " holds 1 tool item(s) and the residue marker of spawn; kept"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			for mode, mod := range map[string]func(*reaper) func(*lastmile.Options){
				"reap":   func(d *reaper) func(*lastmile.Options) { return reap(d) },
				"report": func(d *reaper) func(*lastmile.Options) { return func(o *lastmile.Options) { o.Deleter = d } },
			} {
				t.Run(mode, func(t *testing.T) {
					w, d := singleTool(t)
					c.setup(w)
					before := w.fakes[east].Item(lifecycle.TableName, lifecycle.ResidueKey(tags.ToolSpawn))
					r := lastmile.Run(ctx, w.opts(mod(d), withResidue))
					if w.fakes[east].Status(lifecycle.TableName) == "" {
						t.Fatalf("closed a table that holds another tool's marker: did %v", r.Did)
					}
					if got := seq(append(r.Did, r.WouldDo...), lastmile.KindClearResidueMarker, lastmile.KindCloseTable); len(got) != 0 {
						t.Errorf("did or would %v", got)
					}
					if !has(r.Notes, c.note) {
						t.Errorf("notes %v, want %q", r.Notes, c.note)
					}
					if got := w.fakes[east].Item(lifecycle.TableName, lifecycle.ResidueKey(tags.ToolSpawn)); !reflect.DeepEqual(got, before) {
						t.Error("spawn's marker changed")
					}
				})
			}
		})
	}
}
