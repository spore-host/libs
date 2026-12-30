package lastmile

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/spore-host/libs/footprint"
	"github.com/spore-host/libs/lifecycle"
	"github.com/spore-host/libs/tags"
)

// TestVouchFor (libs#121): the accept of a resume's vouched delete takes a
// row only if it passes footprint.Deletable as planned and as read live, on
// its own and apart from Execute's re-check in the plan's report run.
func TestVouchFor(t *testing.T) {
	const tool, region = tags.ToolCalque, "us-west-2"
	at := time.Date(2026, 12, 30, 0, 0, 0, 0, time.UTC)
	q := footprint.Resource{
		ARN: "arn:aws:sqs:us-west-2:123456789012:calque-pool-a", Type: "AWS::SQS::Queue", Region: region, Name: "calque-pool-a",
		Ownership: footprint.OwnershipTagged, Class: footprint.ClassResidue, Tags: tags.For(tool, region, at, ""),
	}
	p, err := footprint.NewPlan(tool, []footprint.NamePattern{footprint.MustPattern("", "calque-.*")}, []footprint.Resource{q})
	if err != nil {
		t.Fatal(err)
	}
	seenAs := func(live footprint.Resource) *described {
		s := &described{}
		s.put(q.ARN, live)
		return s
	}
	claimed := q
	claimed.Tags = tags.For(tags.ToolSpawn, region, at, "")
	untagged := q
	untagged.Tags = map[string]string{}
	permanent := q
	permanent.Class = footprint.ClassPermanent

	if err := vouchFor(p, seenAs(q))(q); err != nil {
		t.Errorf("planned and live both deletable: %v", err)
	}
	for _, c := range []struct {
		name    string
		planned footprint.Resource
		seen    *described
		why     string
	}{
		{"live tags another tool's", q, seenAs(claimed), "its live tags fail the guard: also claimed by spawn"},
		{"live tags gone", q, seenAs(untagged), "its live tags fail the guard: not tagged"},
		{"live class permanent", q, seenAs(footprint.Resource{Tags: q.Tags, Class: footprint.ClassPermanent}), "its live tags fail the guard: class permanent"},
		{"planned tags another tool's", claimed, seenAs(q), "its planned row fails the guard: also claimed by spawn"},
		{"planned class permanent", permanent, seenAs(q), "its planned row fails the guard: class permanent"},
		{"not read live", q, &described{}, "it was not read live"},
	} {
		if err := vouchFor(p, c.seen)(c.planned); err == nil || !strings.Contains(err.Error(), c.why) {
			t.Errorf("%s: %v, want %q", c.name, err, c.why)
		}
	}
}

// TestOwnStaleTeardown (libs#121): only the tool's own TEARDOWN item under a
// teardown claim (not a lock) may rely on a vouch.
func TestOwnStaleTeardown(t *testing.T) {
	r := &runner{o: Options{Tool: tags.ToolCalque}}
	own := lifecycle.Item{Tool: tags.ToolCalque, State: lifecycle.StateTeardown, Lease: &lifecycle.LeaseInfo{Token: "t"}}
	if !r.ownStaleTeardown(own) {
		t.Error("the tool's own TEARDOWN item under a claim")
	}
	idle := own
	idle.State = lifecycle.StateIdle
	lock := own
	lock.Lease = &lifecycle.LeaseInfo{Token: "t", Kind: "lock"}
	other := own
	other.Tool = tags.ToolSpawn
	none := own
	none.Lease = nil
	for name, it := range map[string]lifecycle.Item{"IDLE": idle, "a lock": lock, "another tool's": other, "no lease": none} {
		if r.ownStaleTeardown(it) {
			t.Errorf("%s: may rely on a vouch", name)
		}
	}
}

// TestRecordingRecordsDescribe: the planning Deleter records what Describe
// answered, and nothing for an error.
func TestRecordingRecordsDescribe(t *testing.T) {
	s := &described{}
	d := recording{Deleter: asPlanned{}, seen: s}
	in := footprint.Resource{ARN: "arn:x", Name: "x"}
	if _, err := d.Describe(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	if got, ok := s.get("arn:x"); !ok || got.Name != "x" {
		t.Errorf("recorded %+v, %v", got, ok)
	}
	if _, ok := s.get("arn:y"); ok {
		t.Error("recorded a resource never described")
	}
}
