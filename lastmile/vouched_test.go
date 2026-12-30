package lastmile_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"github.com/spore-host/libs/footprint"
	"github.com/spore-host/libs/lastmile"
	"github.com/spore-host/libs/lifecycle"
	"github.com/spore-host/libs/tags"
)

// A delete the Deleter cannot probe but vouches for (footprint.ErrNoProbeVouched,
// libs#121): accepted only to resume the tool's own stale TEARDOWN lease, for
// a row that passes footprint.Deletable as planned and as read live.

// vouched is a Prober's answer for arn's delete: it cannot be probed, and the
// Deleter vouches that it never reports a refusal as not found (calque's SQS
// queue since calque#281). Every other delete probes allowed.
func vouched(arn string) func(footprint.Resource) error {
	return func(r footprint.Resource) error {
		if r.ARN == arn {
			return fmt.Errorf("sqs: %w", footprint.ErrNoProbeVouched)
		}
		return nil
	}
}

// westQueue is a tagged queue of the tool in west, deletable as planned.
const westQueue = "arn:aws:sqs:us-west-2:123456789012:lagotto-q"

func withWestQueue(w *world) {
	w.report.Resources = append(w.report.Resources,
		res(westQueue, "AWS::SQS::Queue", west, "lagotto-q", footprint.OwnershipTagged, footprint.ClassResidue))
}

// TestVouchedResumeClaimsAndFinishes: an interrupted teardown of an
// account-wide lease (calque's) that left a queue among its rows is resumed:
// claimed, every row deleted, the queue with no probe, and finished. The
// queue's acceptance is noted before the claim, and its delete says so.
func TestVouchedResumeClaimsAndFinishes(t *testing.T) {
	w, d, _ := accountWide(t)
	d.can = vouched(awWestQ)
	r := lastmile.Run(ctx, w.opts(reap(d), accountWideLease))

	if got := d.deletes(); !reflect.DeepEqual(got, awAll) {
		t.Fatalf("deleted %v, want %v; would %v; notes %v; warnings %v", got, awAll, r.WouldDo, r.Notes, r.Warnings)
	}
	if !reflect.DeepEqual(kinds(r.Did)[lastmile.KindResumeTeardown], []string{globalKey}) {
		t.Errorf("did %v, want the resume claimed", r.Did)
	}
	if _, ok := w.item(lifecycle.ScopeGlobal); ok {
		t.Error("the resumed teardown's item is still there: not finished")
	}
	if !has(r.Notes, "lease finished: the teardown is complete") {
		t.Errorf("notes %v", r.Notes)
	}
	note := "global: AWS::SQS::Queue " + awWestQ + ": accepted with no probe: its delete cannot be probed"
	if !has(r.Notes, note) || !has(w.logs, "lastmile: "+note) {
		t.Errorf("the vouched row is not noted (and logged) accepted: notes %v", r.Notes)
	}
	if n := strings.Count(strings.Join(r.Notes, "\n"), "accepted with no probe"); n != 1 {
		t.Errorf("%d rows noted accepted with no probe, want only the queue", n)
	}
	for _, a := range r.Did {
		if a.Kind != lastmile.KindDelete {
			continue
		}
		unprobed := strings.Contains(a.Detail, "deleted with no probe: ")
		if unprobed != (a.Target == awWestQ) {
			t.Errorf("did %+v: says deleted with no probe = %v, want it only on the queue", a, unprobed)
		}
	}
	if len(r.WouldDo) != 0 || len(r.Warnings) != 0 {
		t.Errorf("would %v, warnings %v", r.WouldDo, r.Warnings)
	}
}

// TestVouchedFreshClaimRefuses: every claim that starts a teardown, rather
// than resuming the tool's own stale TEARDOWN lease, refuses a vouched
// delete as it refuses any delete it cannot probe: nothing claimed, nothing
// deleted, the teardown reported not taken.
func TestVouchedFreshClaimRefuses(t *testing.T) {
	cannotTell := "cannot tell whether it may delete AWS::SQS::Queue " + westQueue + ": sqs: " + footprint.ErrNoProbeVouched.Error()

	t.Run("an idle teardown (FullVisibility)", func(t *testing.T) {
		w := newWorld(t)
		withWestQueue(w)
		if err := w.backend.MarkActive(ctx, tool, west); err != nil {
			t.Fatal(err)
		}
		w.advance(lifecycle.DefaultMarkBound + time.Hour)
		if _, _, err := w.backend.Observe(ctx, tool, west, false); err != nil {
			t.Fatal(err)
		}
		w.advance(grace + time.Hour)
		d := newReaper(w)
		d.can = vouched(westQueue)
		r := lastmile.Run(ctx, w.opts(reap(d), func(o *lastmile.Options) {
			o.Regions = []string{west}
			o.FullVisibility = true
			o.Activity = func(context.Context, string) (bool, error) { return false, nil }
		}))
		if it, _ := w.item(west); it.State != lifecycle.StateIdle || it.Lease != nil {
			t.Errorf("item %+v; want IDLE, not claimed", it)
		}
		if len(d.deletes()) != 0 || len(r.Did) != 0 {
			t.Errorf("deleted %v, did %v", d.deletes(), r.Did)
		}
		if !hasAction(r.WouldDo, lastmile.KindIdleTeardown, "not taken: "+cannotTell) {
			t.Errorf("would %v, want the idle teardown not taken: %s", r.WouldDo, cannotTell)
		}
		if has(r.Notes, "accepted with no probe") {
			t.Errorf("notes %v", r.Notes)
		}
	})

	t.Run("a stale lease on an IDLE item", func(t *testing.T) {
		w := newWorld(t)
		withWestQueue(w)
		staleOnIdle(t, w)
		before := w.raw(west, west)
		d := newReaper(w)
		d.can = vouched(westQueue)
		r := lastmile.Run(ctx, w.opts(reap(d)))
		if !reflect.DeepEqual(w.raw(west, west), before) {
			t.Errorf("the stale item changed: claimed\n before %v\n after  %v", before, w.raw(west, west))
		}
		if len(d.deletes()) != 0 || len(r.Did) != 0 {
			t.Errorf("deleted %v, did %v", d.deletes(), r.Did)
		}
		if !hasAction(r.WouldDo, lastmile.KindResumeTeardown, "not taken: "+cannotTell) {
			t.Errorf("would %v, want the resume not taken: %s", r.WouldDo, cannotTell)
		}
	})

	t.Run("the residue", func(t *testing.T) {
		w := newWorld(t)
		w.report.Resources = append(w.report.Resources, invokeRole())
		if err := w.backend.MarkActive(ctx, tags.ToolSpawn, east); err != nil {
			t.Fatal(err)
		}
		d := newReaper(w)
		d.can = vouched(invokeRole().ARN)
		r := lastmile.Run(ctx, w.opts(reap(d), func(o *lastmile.Options) { o.Residue = []footprint.Resource{invokeRole()} }))
		if len(d.deletes()) != 0 {
			t.Errorf("deleted %v", d.deletes())
		}
		if _, ok := w.item(lifecycle.ScopeGlobal); ok {
			t.Error("the residue's fence was recorded")
		}
		if !hasAction(r.WouldDo, lastmile.KindDelete, "not taken: cannot tell whether it may delete AWS::IAM::Role "+invokeRole().ARN) {
			t.Errorf("would %v", r.WouldDo)
		}
	})
}

// staleOnIdle seeds west's item IDLE past its grace under a dead holder's
// lease: a stale lease, but not a TEARDOWN item's.
func staleOnIdle(t *testing.T, w *world) {
	t.Helper()
	if err := w.backend.MarkActive(ctx, tool, west); err != nil {
		t.Fatal(err)
	}
	ts := func(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }
	if err := w.fakes[west].PutRaw(lifecycle.TableName, map[string]types.AttributeValue{
		"pk":        sv(lifecycle.ItemKey(tool, west)),
		"tool":      sv(string(tool)),
		"scope":     sv(west),
		"state":     sv(string(lifecycle.StateIdle)),
		"epoch":     &types.AttributeValueMemberN{Value: "1"},
		"idleSince": sv(ts(t0.Add(-2 * grace))),
		"lease": &types.AttributeValueMemberM{Value: map[string]types.AttributeValue{
			"token": sv("dead"), "owner": sv("dead-backstop"), "heartbeat": sv(ts(t0.Add(-time.Hour))),
		}},
	}); err != nil {
		t.Fatal(err)
	}
}

// liveTags is a reaper whose Describe reports arn with tags: its live tags,
// unlike its planned ones.
type liveTags struct {
	*reaper
	arn  string
	tags map[string]string
}

func (d liveTags) Describe(ctx context.Context, r footprint.Resource) (footprint.Resource, error) {
	x, err := d.reaper.Describe(ctx, r)
	if err == nil && r.ARN == d.arn {
		x.Tags = d.tags
	}
	return x, err
}

// TestVouchedRowFailingItsLiveTagsRefuses: a vouched row whose live tags fail
// footprint.Deletable (another tool's spore-host:managed-by, or none) claims
// nothing, though its planned tags pass. (Execute's re-check refuses it in
// the plan's report run too; vouchFor checks it again, apart from that:
// TestVouchFor.)
func TestVouchedRowFailingItsLiveTagsRefuses(t *testing.T) {
	for name, live := range map[string]map[string]string{
		"claimed by another tool": tags.For(tags.ToolSpawn, west, t0, ""),
		"untagged":                {},
	} {
		t.Run(name, func(t *testing.T) {
			w, d, _ := accountWide(t)
			d.can = vouched(awWestQ)
			before := w.raw(east, lifecycle.ScopeGlobal)
			r := lastmile.Run(ctx, w.opts(reap(liveTags{reaper: d, arn: awWestQ, tags: live}), accountWideLease))
			if !reflect.DeepEqual(w.raw(east, lifecycle.ScopeGlobal), before) {
				t.Errorf("the stale item changed: claimed\n before %v\n after  %v", before, w.raw(east, lifecycle.ScopeGlobal))
			}
			if len(d.deletes()) != 0 || len(seq(r.Did, lastmile.KindResumeTeardown, lastmile.KindDelete)) != 0 {
				t.Errorf("deleted %v, did %v", d.deletes(), r.Did)
			}
			if !hasAction(r.WouldDo, lastmile.KindResumeTeardown, "not taken: ") ||
				!hasAction(r.WouldDo, lastmile.KindResumeTeardown, "AWS::SQS::Queue "+awWestQ+" (refused: changed since the plan") {
				t.Errorf("would %v, want the resume not taken over the queue's live tags", r.WouldDo)
			}
			if has(r.Notes, "accepted with no probe") {
				t.Errorf("notes %v", r.Notes)
			}
		})
	}
}

// TestVouchedDeleteThatFailsSuspends: the vouch is accepted and the claim
// made, and then the queue's delete fails (IAM refuses it, and the Deleter,
// as it vouched, says so rather than "not found"). The teardown does not
// complete, so the lease is suspended, not finished: the item is IDLE,
// incomplete, its grace kept, for the backstop or a later run, and no lease
// is left for a creator to wait on.
func TestVouchedDeleteThatFailsSuspends(t *testing.T) {
	w, d, _ := accountWide(t)
	it0, _ := w.item(lifecycle.ScopeGlobal)
	d.can = vouched(awWestQ)
	d.del = func(_ context.Context, r footprint.Resource) error {
		if r.ARN == awWestQ {
			return errors.New("AccessDenied: sqs:DeleteQueue")
		}
		return nil
	}
	r := lastmile.Run(ctx, w.opts(reap(d), accountWideLease))

	it, ok := w.item(lifecycle.ScopeGlobal)
	if !ok || it.State != lifecycle.StateIdle || !it.Incomplete || it.Lease != nil || !it.IdleSince.Equal(it0.IdleSince) {
		t.Fatalf("item %+v (present %v); want IDLE, incomplete, no lease, the grace kept: suspended, not finished", it, ok)
	}
	if !has(r.Notes, "lease suspended") || has(r.Notes, "lease finished") {
		t.Errorf("notes %v", r.Notes)
	}
	if !has(r.Warnings, "global: "+awWestQ+": delete failed, with no probe (footprint.ErrNoProbeVouched)") || !has(r.Warnings, "AccessDenied") {
		t.Errorf("warnings %v, want the queue's failed delete, said to be unprobed", r.Warnings)
	}
	if got, want := d.deletes(), []string{awRole, awEastSG, awWestSG, awEUSG}; !reflect.DeepEqual(got, want) {
		t.Errorf("deleted %v, want %v", got, want)
	}
	if w.fakes[east].Status(lifecycle.TableName) == "" {
		t.Error("the control region's table closed while the lease is left")
	}
	w.creatorDoesNotWait(lifecycle.ScopeGlobal)
}

// TestVouchedReport: report mode probes nothing, so it cannot tell which
// rows the Deleter vouches for. For a resume of the tool's own stale
// TEARDOWN lease, each would-delete says that a reap accepts it with no
// probe if its delete cannot be probed and the Deleter vouches for it.
// Another stale lease's rows, and rows planned with a Deleter that is no
// Prober, say nothing of it.
func TestVouchedReport(t *testing.T) {
	const says = "a reap that resumes this stale teardown accepts it with no probe when the Deleter vouches"
	t.Run("the tool's own stale TEARDOWN lease", func(t *testing.T) {
		w, d, _ := accountWide(t)
		d.can = vouched(awWestQ)
		writes := w.writes()
		r := lastmile.Run(ctx, w.opts(func(o *lastmile.Options) { o.Deleter = d }, accountWideLease))
		if got := kinds(r.WouldDo)[lastmile.KindDelete]; !reflect.DeepEqual(got, awAll) {
			t.Fatalf("would delete %v, want %v", got, awAll)
		}
		for _, a := range r.WouldDo {
			if a.Kind == lastmile.KindDelete && !strings.Contains(a.Detail, says) {
				t.Errorf("would %+v, want it to say %q", a, says)
			}
		}
		if !has(w.logs, "lastmile: would delete AWS::SQS::Queue "+awWestQ+" (if its delete cannot be probed, "+says) {
			t.Errorf("logs %v", w.logs)
		}
		if len(d.probes()) != 0 || len(d.deletes()) != 0 || w.writes() != writes {
			t.Errorf("report mode probed %v, deleted %v, wrote %d", d.probes(), d.deletes(), w.writes()-writes)
		}
	})
	t.Run("a stale lease on an IDLE item", func(t *testing.T) {
		w := newWorld(t)
		withWestQueue(w)
		staleOnIdle(t, w)
		d := newReaper(w)
		r := lastmile.Run(ctx, w.opts(func(o *lastmile.Options) { o.Deleter = d }))
		if !reflect.DeepEqual(kinds(r.WouldDo)[lastmile.KindResumeTeardown], []string{lifecycle.ItemKey(tool, west)}) ||
			!strings.Contains(fmt.Sprint(kinds(r.WouldDo)[lastmile.KindDelete]), westQueue) {
			t.Fatalf("would %v", r.WouldDo)
		}
		if hasAction(r.WouldDo, lastmile.KindDelete, says) {
			t.Errorf("would %v: an IDLE item's rows say a reap accepts a vouch", r.WouldDo)
		}
	})
	t.Run("a Deleter that is no Prober", func(t *testing.T) {
		w, _, _ := accountWide(t)
		r := lastmile.Run(ctx, w.opts(accountWideLease))
		if got := kinds(r.WouldDo)[lastmile.KindDelete]; !reflect.DeepEqual(got, awAll) {
			t.Fatalf("would delete %v, want %v", got, awAll)
		}
		if hasAction(r.WouldDo, lastmile.KindDelete, says) {
			t.Errorf("would %v: rows say a reap accepts a vouch it cannot make", r.WouldDo)
		}
	})
}
