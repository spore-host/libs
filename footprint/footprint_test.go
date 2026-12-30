package footprint_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/spore-host/libs/footprint"
	"github.com/spore-host/libs/lifecycle"
	"github.com/spore-host/libs/lifecycle/lifecycletest"
	"github.com/spore-host/libs/tags"
)

const tool = tags.ToolLagotto

var (
	ctx      = context.Background()
	now      = time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC)
	patterns = []footprint.NamePattern{
		footprint.MustPattern("", `lagotto-[a-z0-9-]+`),
		footprint.MustPattern("AWS::IAM::Role", `LagottoPoller`),
	}
)

func managed() map[string]string { return tags.For(tool, "us-west-2", now, "") }

// res is a resource the guard accepts.
func res(arn, name string, deps ...string) footprint.Resource {
	return footprint.Resource{
		ARN: arn, Type: "AWS::SQS::Queue", Region: "us-west-2", Name: name,
		Ownership: footprint.OwnershipTagged, Class: footprint.ClassResidue,
		DependsOn: deps, Tags: managed(),
	}
}

func TestDeletableTruthTable(t *testing.T) {
	base := res("arn:aws:sqs:us-west-2:1:lagotto-q", "lagotto-q")
	if ok, why := footprint.Deletable(base, tool, patterns); !ok {
		t.Fatalf("base resource refused: %s", why)
	}
	for _, c := range []footprint.Class{footprint.ClassLitter, footprint.ClassResidue} {
		r := base
		r.Class = c
		if ok, why := footprint.Deletable(r, tool, patterns); !ok {
			t.Errorf("class %s refused: %s", c, why)
		}
	}
	role := base
	role.Type, role.Name = "AWS::IAM::Role", "LagottoPoller"
	if ok, why := footprint.Deletable(role, tool, patterns); !ok {
		t.Errorf("typed pattern refused: %s", why)
	}

	with := func(f func(r *footprint.Resource)) footprint.Resource {
		r := base
		r.Tags = managed()
		f(&r)
		return r
	}
	for _, c := range []struct {
		name string
		r    footprint.Resource
		tool tags.Tool
		want string
	}{
		{"legacy-name ownership", with(func(r *footprint.Resource) { r.Ownership = footprint.OwnershipLegacyName }), tool, "legacy-name"},
		{"foreign ownership", with(func(r *footprint.Resource) { r.Ownership = footprint.OwnershipForeign }), tool, "foreign"},
		{"no ownership", with(func(r *footprint.Resource) { r.Ownership = "" }), tool, "ownership"},
		{"untagged", with(func(r *footprint.Resource) { r.Tags = nil }), tool, "not tagged"},
		{"own legacy tag only", with(func(r *footprint.Resource) {
			r.Tags = map[string]string{"lagotto:managed": "cli"}
		}), tool, "not tagged spore-host:managed-by=lagotto"},
		// Another tool's claim names that tool (TestDeletableClaims).
		{"another tool's", with(func(r *footprint.Resource) { r.Tags[tags.ManagedBy] = string(tags.ToolSpawn) }), tool,
			"also claimed by spawn (spore-host:managed-by)"},
		{"wrong tool asking", base, tags.ToolSpawn, "also claimed by lagotto (spore-host:managed-by)"},
		{"no tool asking", base, "", "no tool"},
		{"service", with(func(r *footprint.Resource) { r.Tags[tags.Role] = tags.RoleService }), tool, "service"},
		{"permanent tag", with(func(r *footprint.Resource) { r.Tags[tags.Permanent] = tags.PermanentTrue }), tool, "permanent"},
		{"boundary by ARN", with(func(r *footprint.Resource) {
			r.ARN = "arn:aws:iam::1:policy/spore-host/spawn-instance-boundary"
		}), tool, "spawn-instance-boundary"},
		{"boundary by name", with(func(r *footprint.Resource) {
			r.Type, r.Name = "AWS::IAM::ManagedPolicy", footprint.BoundaryPolicyName
		}), tool, "spawn-instance-boundary"},
		{"user data", with(func(r *footprint.Resource) { r.Class = footprint.ClassUserData }), tool, "user-data"},
		{"active", with(func(r *footprint.Resource) { r.Class = footprint.ClassActive }), tool, footprint.ReasonInUse},
		{"stack-owned", with(func(r *footprint.Resource) { r.Tags[footprint.StackNameTag] = "lagotto" }), tool,
			"owned by CloudFormation stack lagotto; delete or update the stack"},
		{"stack-owned, by stack id", with(func(r *footprint.Resource) {
			r.Tags[footprint.StackIDTag] = "arn:aws:cloudformation:us-west-2:1:stack/lagotto/0f1e2d3c-aaaa-bbbb-cccc-1234567890ab"
		}), tool, "owned by CloudFormation stack lagotto;"},
		{"stack-owned residue", with(func(r *footprint.Resource) {
			r.Class = footprint.ClassResidue
			r.Tags[footprint.StackNameTag] = "spawn-ttl-reaper-ec2"
		}), tool, "stack spawn-ttl-reaper-ec2"},
		// The first rule that fails is the reason: user data says so before
		// the stack does, and the stack (which outlasts any use) before
		// "in use".
		{"stack-owned user data", with(func(r *footprint.Resource) {
			r.Class = footprint.ClassUserData
			r.Tags[footprint.StackNameTag] = "lagotto"
		}), tool, "class user-data"},
		{"stack-owned and active", with(func(r *footprint.Resource) {
			r.Class = footprint.ClassActive
			r.Tags[footprint.StackNameTag] = "lagotto"
		}), tool, "owned by CloudFormation stack lagotto"},
		{"stack-owned, no pattern", with(func(r *footprint.Resource) {
			r.Name = "spawn-q"
			r.Tags[footprint.StackNameTag] = "lagotto"
		}), tool, "owned by CloudFormation stack"},
		{"permanent class", with(func(r *footprint.Resource) { r.Class = footprint.ClassPermanent }), tool, "permanent"},
		{"no class", with(func(r *footprint.Resource) { r.Class = "" }), tool, "not a known class"},
		{"unknown class", with(func(r *footprint.Resource) { r.Class = "orphan" }), tool, "not a known class"},
		{"name matches no pattern", with(func(r *footprint.Resource) { r.Name = "spawn-q" }), tool, "matches none"},
		{"pattern is anchored", with(func(r *footprint.Resource) { r.Name = "x-lagotto-q" }), tool, "matches none"},
		{"typed pattern, other type", with(func(r *footprint.Resource) { r.Name = "LagottoPoller" }), tool, "matches none"},
	} {
		ok, why := footprint.Deletable(c.r, c.tool, patterns)
		if ok || !strings.Contains(why, c.want) {
			t.Errorf("%s: Deletable = %v, %q; want false with %q", c.name, ok, why, c.want)
		}
	}
	// Without patterns nothing matches; a pattern with no regexp matches
	// nothing.
	if ok, _ := footprint.Deletable(base, tool, nil); ok {
		t.Error("deletable with no patterns")
	}
	if ok, _ := footprint.Deletable(base, tool, []footprint.NamePattern{{}}); ok {
		t.Error("deletable by a zero pattern")
	}
	// A legacy-name resource with every other condition met is still refused.
	legacy := base
	legacy.Ownership = footprint.OwnershipLegacyName
	if ok, _ := footprint.Deletable(legacy, tool, patterns); ok {
		t.Error("legacy-name resource deletable")
	}
	// Deletable judges; it does not reclass. A stack-owned or active
	// resource keeps its class.
	owned := with(func(r *footprint.Resource) { r.Tags[footprint.StackNameTag] = "lagotto" })
	if ok, _ := footprint.Deletable(owned, tool, patterns); ok || owned.Class != footprint.ClassResidue {
		t.Errorf("stack-owned: deletable %v, class %s", ok, owned.Class)
	}
}

// TestDeletableClaims: a resource another tool claims is refused, with that
// tool and its tag named, and where two tools claim one resource neither may
// delete it (libs#87). spore-host:managed-by is the claim: another tool's
// legacy tag beside it is none, so calque deletes its own real-run role even
// though spawn's library stamped spawn's legacy pair on it.
func TestDeletableClaims(t *testing.T) {
	const (
		spawn   = tags.ToolSpawn
		calque  = tags.ToolCalque
		lagotto = tags.ToolLagotto
	)
	spawnPair := map[string]string{"spawn:managed": "true", "spawn:created-by": "spawn"}
	set := func(ms ...map[string]string) map[string]string {
		out := map[string]string{tags.Created: tags.FormatCreated(now), tags.Schema: tags.SchemaVersion}
		for _, m := range ms {
			for k, v := range m {
				out[k] = v
			}
		}
		return out
	}
	role := func(t map[string]string) footprint.Resource {
		return footprint.Resource{
			ARN: "arn:aws:iam::1:role/calque-real-run-0a1b", Type: "AWS::IAM::Role", Region: "global",
			Name: "calque-real-run-0a1b", Ownership: footprint.OwnershipTagged, Class: footprint.ClassLitter, Tags: t,
		}
	}
	anyTool := []footprint.NamePattern{footprint.MustPattern("AWS::IAM::Role", `[a-z]+-real-run-[0-9a-f]+`)}

	calqueViaSpawn := set(spawnPair, map[string]string{tags.ManagedBy: "calque", "calque:managed": "true"})
	lagottoOwn := set(map[string]string{tags.ManagedBy: "lagotto", "lagotto:managed": "instance-profile"})
	lagotto341 := set(spawnPair, lagottoOwn)
	twoLegacy := set(spawnPair, map[string]string{"calque:managed": "true"})
	spawnWithCalqueLegacy := set(map[string]string{tags.ManagedBy: "spawn", "calque:managed": "true"})

	for _, c := range []struct {
		name string
		tags map[string]string
		tool tags.Tool
		want string // "" for deletable, else the exact reason
	}{
		// managed-by=calque and spawn's legacy pair: calque's only.
		{"calque via spawn's library, for calque", calqueViaSpawn, calque, ""},
		{"calque via spawn's library, for spawn", calqueViaSpawn, spawn, "also claimed by calque (spore-host:managed-by)"},
		{"calque via spawn's library, for lagotto", calqueViaSpawn, lagotto, "also claimed by calque (spore-host:managed-by)"},

		// managed-by=lagotto and lagotto:managed: lagotto's.
		{"lagotto's own, for lagotto", lagottoOwn, lagotto, ""},
		{"lagotto's own, for spawn", lagottoOwn, spawn, "also claimed by lagotto (spore-host:managed-by)"},
		{"lagotto's own, for calque", lagottoOwn, calque, "also claimed by lagotto (spore-host:managed-by)"},
		{"lagotto#341, for lagotto", lagotto341, lagotto, ""},
		{"lagotto#341, for spawn", lagotto341, spawn, "also claimed by lagotto (spore-host:managed-by)"},

		// No managed-by, spawn's and calque's legacy tags: two claimants,
		// refused for both, each naming the other.
		{"two legacy claims, for spawn", twoLegacy, spawn, "also claimed by calque (calque:managed)"},
		{"two legacy claims, for calque", twoLegacy, calque, "also claimed by spawn (spawn:managed)"},
		{"two legacy claims, for lagotto", twoLegacy, lagotto, "also claimed by calque (calque:managed)"},

		// managed-by=spawn and calque:managed=true: managed-by wins.
		{"spawn's managed-by, calque's legacy, for spawn", spawnWithCalqueLegacy, spawn, ""},
		{"spawn's managed-by, calque's legacy, for calque", spawnWithCalqueLegacy, calque, "also claimed by spawn (spore-host:managed-by)"},

		// Its own legacy tags alone are no managed-by: refused, but no
		// other tool claims it.
		{"spawn's legacy pair alone, for spawn", set(spawnPair), spawn, "not tagged spore-host:managed-by=spawn"},
		{"spawn's legacy pair alone, for calque", set(spawnPair), calque, "also claimed by spawn (spawn:managed)"},
		{"spawn:created-by alone, for calque", set(map[string]string{"spawn:created-by": "spawn"}), calque, "also claimed by spawn (spawn:created-by)"},
		{"the shared table, for spawn", set(map[string]string{tags.ManagedBy: string(tags.ToolShared)}), spawn,
			"also claimed by spore-host (spore-host:managed-by)"},
	} {
		ok, why := footprint.Deletable(role(c.tags), c.tool, anyTool)
		if ok != (c.want == "") || why != c.want {
			t.Errorf("%s: Deletable = %v, %q; want %v, %q", c.name, ok, why, c.want == "", c.want)
		}
	}

	// The claim is judged after ownership (a name-only match says so first)
	// and before every rule that follows it.
	claimed := role(twoLegacy)
	claimed.Ownership = footprint.OwnershipLegacyName
	if _, why := footprint.Deletable(claimed, spawn, anyTool); !strings.Contains(why, `ownership is "legacy-name"`) {
		t.Errorf("legacy-name and claimed: %q", why)
	}
	claimed = role(set(calqueViaSpawn, map[string]string{tags.Permanent: tags.PermanentTrue}))
	claimed.Class = footprint.ClassUserData
	if _, why := footprint.Deletable(claimed, spawn, anyTool); why != footprint.ClaimedReason(calque, tags.ManagedBy) {
		t.Errorf("claimed, permanent and user data: %q", why)
	}
}

func TestOwningStack(t *testing.T) {
	const prodID = "arn:aws:cloudformation:us-west-2:1:stack/lagotto/0f1e2d3c"
	for label, c := range map[string]struct {
		tags     map[string]string
		released string
		name, id string
		owner    string
	}{
		"no tags":       {nil, "", "", "", ""},
		"other aws tag": {map[string]string{"aws:cloudformation:logical-id": "Poller"}, "", "", "", ""},
		"stack name":    {map[string]string{footprint.StackNameTag: "lagotto"}, "", "lagotto", "", "lagotto"},
		"name and id": {map[string]string{footprint.StackNameTag: "lagotto", footprint.StackIDTag: prodID},
			"", "lagotto", prodID, "lagotto"},
		"id only": {map[string]string{footprint.StackIDTag: "arn:aws:cloudformation:us-west-2:1:stack/spawn-ttl-reaper-ec2/uuid"},
			"", "spawn-ttl-reaper-ec2", "arn:aws:cloudformation:us-west-2:1:stack/spawn-ttl-reaper-ec2/uuid", "spawn-ttl-reaper-ec2"},
		"id without uuid": {map[string]string{footprint.StackIDTag: "arn:aws:cloudformation:us-west-2:1:stack/lagotto"},
			"", "lagotto", "arn:aws:cloudformation:us-west-2:1:stack/lagotto", "lagotto"},
		"unparsable id":    {map[string]string{footprint.StackIDTag: "stack-1234"}, "", "stack-1234", "stack-1234", "stack-1234"},
		"blank name alone": {map[string]string{footprint.StackNameTag: " "}, "", "", "", ""},
		// A tool that found the stack gone, or failed, releases the
		// resource, by the stack's ID or its name.
		"released by id": {map[string]string{footprint.StackNameTag: "lagotto", footprint.StackIDTag: prodID},
			prodID, "lagotto", prodID, ""},
		"released by name": {map[string]string{footprint.StackNameTag: "lagotto", footprint.StackIDTag: prodID},
			"lagotto", "lagotto", prodID, ""},
		// A release names the stack it releases: not another stack, nor
		// another incarnation of the same name.
		"released, another stack": {map[string]string{footprint.StackNameTag: "lagotto"}, "lagotto-prod", "lagotto", "", "lagotto"},
		"released, another stack id": {map[string]string{footprint.StackNameTag: "lagotto", footprint.StackIDTag: prodID},
			"arn:aws:cloudformation:us-west-2:1:stack/lagotto/99999999", "lagotto", prodID, "lagotto"},
		"released, no stack": {nil, "lagotto", "", "", ""},
	} {
		r := footprint.Resource{Tags: c.tags, StackReleased: c.released}
		name, id, ok := footprint.TaggedStack(r)
		if name != c.name || id != c.id || ok != (c.name != "") {
			t.Errorf("%s: TaggedStack = %q, %q, %v; want %q, %q", label, name, id, ok, c.name, c.id)
		}
		if got := footprint.OwningStack(r); got != c.owner {
			t.Errorf("%s: OwningStack = %q, want %q", label, got, c.owner)
		}
	}
	if got := footprint.StackReason("lagotto"); got != "owned by CloudFormation stack lagotto; delete or update the stack" {
		t.Errorf("StackReason = %q", got)
	}
}

func TestDeletableReleasedStack(t *testing.T) {
	// What a deleted stack retained carries its tags for good; the tool that
	// found the stack gone releases it, and it is judged as ever.
	const id = "arn:aws:cloudformation:us-west-2:1:stack/lagotto/1"
	r := res("arn:aws:sqs:us-west-2:1:lagotto-q", "lagotto-q")
	r.Tags[footprint.StackNameTag], r.Tags[footprint.StackIDTag] = "lagotto", id
	if ok, why := footprint.Deletable(r, tool, patterns); ok || why != footprint.StackReason("lagotto") {
		t.Errorf("stack-owned: %v, %q", ok, why)
	}
	r.StackReleased = id
	if ok, why := footprint.Deletable(r, tool, patterns); !ok {
		t.Errorf("released: refused: %s", why)
	}
	// Released, it is still judged by every other rule.
	r.Class = footprint.ClassActive
	if ok, why := footprint.Deletable(r, tool, patterns); ok || why != footprint.ReasonInUse {
		t.Errorf("released and active: %v, %q", ok, why)
	}
	r.Class = footprint.ClassUserData
	if ok, _ := footprint.Deletable(r, tool, patterns); ok {
		t.Error("released user data deletable")
	}
}

func TestNewPattern(t *testing.T) {
	if _, err := footprint.NewPattern("", "("); err == nil {
		t.Error("bad expression compiled")
	}
	defer func() {
		if recover() == nil {
			t.Error("MustPattern did not panic on a bad expression")
		}
	}()
	footprint.MustPattern("", "(")
}

func arns(p *footprint.Plan) []string {
	var out []string
	for _, s := range p.Steps {
		out = append(out, s.Resource.ARN)
	}
	return out
}

func TestPlanOrdersDependentsFirst(t *testing.T) {
	// instance depends on sg and role; sg depends on vpc; role is
	// independent of vpc. "ext" is not in the plan.
	in := []footprint.Resource{
		res("vpc", "lagotto-vpc"),
		res("sg", "lagotto-sg", "vpc", "vpc", "ext"),
		res("role", "lagotto-role"),
		res("instance", "lagotto-i", "sg", "role"),
		res("lone", "lagotto-lone"),
	}
	p, err := footprint.NewPlan(tool, patterns, in)
	if err != nil {
		t.Fatal(err)
	}
	pos := map[string]int{}
	for i, a := range arns(p) {
		pos[a] = i
	}
	for _, e := range [][2]string{{"instance", "sg"}, {"instance", "role"}, {"sg", "vpc"}} {
		if pos[e[0]] > pos[e[1]] {
			t.Errorf("%s is deleted after %s, which it depends on: %v", e[0], e[1], arns(p))
		}
	}
	// Ties keep the input order.
	if want := []string{"instance", "sg", "vpc", "role", "lone"}; !reflect.DeepEqual(arns(p), want) {
		t.Errorf("order = %v, want %v", arns(p), want)
	}
	if got := p.Steps[pos["instance"]].Then; !reflect.DeepEqual(got, []int{pos["sg"], pos["role"]}) {
		t.Errorf("instance's Then = %v", got)
	}
	if got := p.Steps[pos["sg"]].Then; !reflect.DeepEqual(got, []int{pos["vpc"]}) {
		t.Errorf("sg's Then = %v (the duplicate and the external dependency must be dropped)", got)
	}
	if p.Tool != tool || len(p.Patterns) != len(patterns) {
		t.Error("plan lost its tool or patterns")
	}
	if empty, err := footprint.NewPlan(tool, patterns, nil); err != nil || len(empty.Steps) != 0 {
		t.Errorf("empty plan = %v, %v", empty, err)
	}
}

func TestPlanDetectsCycles(t *testing.T) {
	_, err := footprint.NewPlan(tool, patterns, []footprint.Resource{
		res("a", "lagotto-a", "b"),
		res("b", "lagotto-b", "c"),
		res("c", "lagotto-c", "a", "d"),
		res("d", "lagotto-d"),
		res("e", "lagotto-e", "a"), // depends on the cycle: orderable
	})
	var ce *footprint.CycleError
	if !errors.As(err, &ce) {
		t.Fatalf("cycle = %v", err)
	}
	if want := []string{"a", "b", "c", "d"}; !reflect.DeepEqual(ce.ARNs, want) {
		t.Errorf("cycle ARNs = %v, want %v", ce.ARNs, want)
	}
	if !strings.Contains(err.Error(), "a, b, c, d") {
		t.Errorf("error = %q", err)
	}
	if _, err := footprint.NewPlan(tool, patterns, []footprint.Resource{res("a", "lagotto-a", "a")}); !errors.As(err, &ce) {
		t.Errorf("self-dependency = %v", err)
	}
	if _, err := footprint.NewPlan(tool, patterns, []footprint.Resource{res("a", "x"), res("a", "y")}); err == nil {
		t.Error("duplicate ARN accepted")
	}
	if _, err := footprint.NewPlan(tool, patterns, []footprint.Resource{res("", "x")}); err == nil {
		t.Error("empty ARN accepted")
	}
}

// fakeDeleter holds the live state of the resources.
type fakeDeleter struct {
	live        map[string]footprint.Resource
	describeErr map[string]error
	deleteErr   map[string]error
	calls       []string
	onDelete    func(arn string)
}

func newDeleter(rs ...footprint.Resource) *fakeDeleter {
	d := &fakeDeleter{live: map[string]footprint.Resource{}, describeErr: map[string]error{}, deleteErr: map[string]error{}}
	for _, r := range rs {
		d.live[r.ARN] = r
	}
	return d
}

func (d *fakeDeleter) Describe(_ context.Context, r footprint.Resource) (footprint.Resource, error) {
	d.calls = append(d.calls, "describe "+r.ARN)
	if err := d.describeErr[r.ARN]; err != nil {
		return footprint.Resource{}, err
	}
	l, ok := d.live[r.ARN]
	if !ok {
		return footprint.Resource{}, footprint.ErrNotFound
	}
	// Report only what a describe call sees: tags (copied), and the class
	// and stack release a tool's re-check may judge.
	cp := map[string]string{}
	for k, v := range l.Tags {
		cp[k] = v
	}
	return footprint.Resource{ARN: l.ARN, Tags: cp, Class: l.Class, StackReleased: l.StackReleased}, nil
}

func (d *fakeDeleter) Delete(_ context.Context, r footprint.Resource) error {
	d.calls = append(d.calls, "delete "+r.ARN)
	if d.onDelete != nil {
		d.onDelete(r.ARN)
	}
	if err := d.deleteErr[r.ARN]; err != nil {
		return err
	}
	if _, ok := d.live[r.ARN]; !ok {
		return footprint.ErrNotFound
	}
	delete(d.live, r.ARN)
	return nil
}

func (d *fakeDeleter) deletes() []string {
	var out []string
	for _, c := range d.calls {
		if strings.HasPrefix(c, "delete ") {
			out = append(out, strings.TrimPrefix(c, "delete "))
		}
	}
	return out
}

// claim returns a real teardown lease on a lifecycle fake, and a second
// client on the same table.
func claim(t *testing.T) (*lifecycle.Lease, *lifecycle.Client, *lifecycletest.Fake) {
	t.Helper()
	f := lifecycletest.New()
	mk := func(owner string) *lifecycle.Client {
		c, err := lifecycle.New(lifecycle.Options{
			DynamoDB: func(string) (lifecycle.API, error) { return f, nil },
			Owner:    owner,
			Now:      func() time.Time { return now },
		})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	c := mk("backstop")
	if _, _, err := c.Observe(ctx, tool, "us-west-2", false); err != nil {
		t.Fatal(err)
	}
	l, err := c.Claim(ctx, tool, "us-west-2", 0)
	if err != nil {
		t.Fatal(err)
	}
	return l, mk("other"), f
}

func plan(t *testing.T, rs ...footprint.Resource) *footprint.Plan {
	t.Helper()
	p, err := footprint.NewPlan(tool, patterns, rs)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func outcomes(r *footprint.Result) map[string]footprint.Outcome {
	m := map[string]footprint.Outcome{}
	for _, a := range r.Actions {
		m[a.ARN] = a.Outcome
	}
	return m
}

func TestExecuteReapDeletesInOrder(t *testing.T) {
	rs := []footprint.Resource{res("vpc", "lagotto-vpc"), res("sg", "lagotto-sg", "vpc"), res("i", "lagotto-i", "sg")}
	d := newDeleter(rs...)
	l, c, _ := claim(t)
	r, err := footprint.Execute(ctx, plan(t, rs...), footprint.ModeReap, d, l)
	if err != nil {
		t.Fatal(err)
	}
	if got := d.deletes(); !reflect.DeepEqual(got, []string{"i", "sg", "vpc"}) {
		t.Errorf("deleted %v, want dependents first", got)
	}
	// Every delete was preceded by its re-check.
	want := []string{"describe i", "delete i", "describe sg", "delete sg", "describe vpc", "delete vpc"}
	if !reflect.DeepEqual(d.calls, want) {
		t.Errorf("calls = %v", d.calls)
	}
	if r.Count(footprint.OutcomeDeleted) != 3 || r.Mode != footprint.ModeReap || r.Tool != string(tool) {
		t.Errorf("result = %+v", r)
	}
	// The lease heartbeat named each step.
	it, _, _ := c.Get(ctx, tool, "us-west-2")
	if it.Lease == nil || it.Lease.Step != "delete AWS::SQS::Queue vpc" {
		t.Errorf("lease after the run = %+v", it.Lease)
	}
}

func TestExecuteReportModeDeletesNothing(t *testing.T) {
	rs := []footprint.Resource{res("a", "lagotto-a"), res("b", "lagotto-b", "a"), res("user", "lagotto-results")}
	rs[2].Class = footprint.ClassUserData
	for _, withLease := range []bool{false, true} {
		d := newDeleter(rs...)
		var l *lifecycle.Lease
		var c *lifecycle.Client
		if withLease {
			l, c, _ = claim(t)
		}
		r, err := footprint.Execute(ctx, plan(t, rs...), footprint.ModeReport, d, l)
		if err != nil {
			t.Fatal(err)
		}
		if len(d.deletes()) != 0 {
			t.Errorf("report mode deleted %v", d.deletes())
		}
		want := map[string]footprint.Outcome{"b": footprint.OutcomeWouldDelete, "a": footprint.OutcomeWouldDelete, "user": footprint.OutcomeKept}
		if got := outcomes(r); !reflect.DeepEqual(got, want) {
			t.Errorf("report outcomes = %v, want %v", got, want)
		}
		if withLease {
			if it, _, _ := c.Get(ctx, tool, "us-west-2"); it.Lease.Step == "" {
				t.Error("report mode with a lease did not heartbeat")
			}
		}
	}
}

func TestExecuteRefusesWhatChangedSinceThePlan(t *testing.T) {
	for name, change := range map[string]func(r *footprint.Resource){
		"tag removed":      func(r *footprint.Resource) { delete(r.Tags, tags.ManagedBy) },
		"retagged":         func(r *footprint.Resource) { r.Tags[tags.ManagedBy] = string(tags.ToolSpawn) },
		"made permanent":   func(r *footprint.Resource) { r.Tags[tags.Permanent] = tags.PermanentTrue },
		"became service":   func(r *footprint.Resource) { r.Tags[tags.Role] = tags.RoleService },
		"became user data": func(r *footprint.Resource) { r.Class = footprint.ClassUserData },
		"became active":    func(r *footprint.Resource) { r.Class = footprint.ClassActive },
		"a stack took it":  func(r *footprint.Resource) { r.Tags[footprint.StackNameTag] = "lagotto" },
	} {
		t.Run(name, func(t *testing.T) {
			rs := []footprint.Resource{res("dep", "lagotto-dep"), res("x", "lagotto-x", "dep"), res("other", "lagotto-other")}
			p := plan(t, rs...)
			d := newDeleter(rs...)
			live := d.live["x"]
			live.Tags = managed()
			change(&live)
			d.live["x"] = live
			l, _, _ := claim(t)
			r, err := footprint.Execute(ctx, p, footprint.ModeReap, d, l)
			if err != nil {
				t.Fatalf("a refusal is not an error: %v", err)
			}
			want := map[string]footprint.Outcome{"x": footprint.OutcomeRefused, "dep": footprint.OutcomeSkipped, "other": footprint.OutcomeDeleted}
			if got := outcomes(r); !reflect.DeepEqual(got, want) {
				t.Errorf("outcomes = %v, want %v", got, want)
			}
			if got := d.deletes(); !reflect.DeepEqual(got, []string{"other"}) {
				t.Errorf("deleted %v", got)
			}
		})
	}
}

// TestExecuteRefusesWhatAnotherToolClaims: the live re-check refuses a row
// that another tool came to claim between the plan and the delete, and says
// which tool; a row planned as claimed is kept. Another tool's legacy tag
// beside the row's own managed-by is no claim, so that row is deleted.
func TestExecuteRefusesWhatAnotherToolClaims(t *testing.T) {
	for _, c := range []struct {
		name   string
		change func(t map[string]string)
		want   footprint.Outcome
		reason string
	}{
		{"retagged for calque", func(t map[string]string) { t[tags.ManagedBy] = string(tags.ToolCalque) },
			footprint.OutcomeRefused, "changed since the plan: also claimed by calque (spore-host:managed-by)"},
		{"managed-by gone, its own and spawn's legacy tags", func(t map[string]string) {
			delete(t, tags.ManagedBy)
			t["lagotto:managed"], t["spawn:managed"] = "cli", "true"
		}, footprint.OutcomeRefused, "changed since the plan: also claimed by spawn (spawn:managed)"},
		{"gained spawn's legacy pair beside its managed-by", func(t map[string]string) {
			t["spawn:managed"], t["spawn:created-by"] = "true", "spawn"
		}, footprint.OutcomeDeleted, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			rs := []footprint.Resource{res("dep", "lagotto-dep"), res("x", "lagotto-x", "dep"), res("other", "lagotto-other")}
			p := plan(t, rs...)
			d := newDeleter(rs...)
			live := d.live["x"]
			live.Tags = managed()
			c.change(live.Tags)
			d.live["x"] = live
			l, _, _ := claim(t)
			r, err := footprint.Execute(ctx, p, footprint.ModeReap, d, l)
			if err != nil {
				t.Fatalf("a refusal is not an error: %v", err)
			}
			var got footprint.Action
			for _, a := range r.Actions {
				if a.ARN == "x" {
					got = a
				}
			}
			if got.Outcome != c.want || got.Reason != c.reason {
				t.Errorf("x: %s %q, want %s %q", got.Outcome, got.Reason, c.want, c.reason)
			}
			wantDeleted := []string{"x", "dep", "other"}
			if c.want != footprint.OutcomeDeleted {
				wantDeleted = []string{"other"} // x kept, and dep, which x depends on, skipped
			}
			if got := d.deletes(); !reflect.DeepEqual(got, wantDeleted) {
				t.Errorf("deleted %v, want %v", got, wantDeleted)
			}
		})
	}

	// Planned with another tool's claim: kept as planned, never read again.
	claimed := res("y", "lagotto-y")
	claimed.Tags["calque:managed"] = "true"
	delete(claimed.Tags, tags.ManagedBy)
	d := newDeleter(claimed)
	l, _, _ := claim(t)
	r, err := footprint.Execute(ctx, plan(t, claimed), footprint.ModeReap, d, l)
	if err != nil {
		t.Fatal(err)
	}
	if a := r.Actions[0]; a.Outcome != footprint.OutcomeKept || a.Reason != "also claimed by calque (calque:managed)" || len(d.calls) != 0 {
		t.Errorf("planned claimed: %s %q, calls %v", a.Outcome, a.Reason, d.calls)
	}
}

func TestExecuteNotFoundIsSuccess(t *testing.T) {
	rs := []footprint.Resource{res("dep", "lagotto-dep"), res("gone-early", "lagotto-g1", "dep"), res("gone-late", "lagotto-g2", "dep")}
	d := newDeleter(rs...)
	delete(d.live, "gone-early")
	d.deleteErr["gone-late"] = errors.Join(errors.New("NoSuchEntity"), footprint.ErrNotFound)
	l, _, _ := claim(t)
	r, err := footprint.Execute(ctx, plan(t, rs...), footprint.ModeReap, d, l)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]footprint.Outcome{"gone-early": footprint.OutcomeGone, "gone-late": footprint.OutcomeGone, "dep": footprint.OutcomeDeleted}
	if got := outcomes(r); !reflect.DeepEqual(got, want) {
		t.Errorf("outcomes = %v, want %v", got, want)
	}
	if !contains(d.calls, "delete dep") || contains(d.calls, "delete gone-early") {
		t.Errorf("calls = %v", d.calls)
	}
}

func TestExecuteStopsWhenTheLeaseIsLost(t *testing.T) {
	rs := []footprint.Resource{res("a", "lagotto-a"), res("b", "lagotto-b"), res("c", "lagotto-c"), res("d", "lagotto-d")}
	d := newDeleter(rs...)
	l, other, _ := claim(t)
	d.onDelete = func(arn string) {
		if arn == "b" {
			// A user starts using the tool mid-teardown: activity observed.
			if _, _, err := other.Observe(ctx, tool, "us-west-2", true); err != nil {
				t.Error(err)
			}
		}
	}
	r, err := footprint.Execute(ctx, plan(t, rs...), footprint.ModeReap, d, l)
	if !errors.Is(err, lifecycle.ErrLeaseLost) {
		t.Fatalf("Execute = %v, want ErrLeaseLost", err)
	}
	want := map[string]footprint.Outcome{"a": footprint.OutcomeDeleted, "b": footprint.OutcomeDeleted, "c": footprint.OutcomeStopped, "d": footprint.OutcomeNotRun}
	if got := outcomes(r); !reflect.DeepEqual(got, want) {
		t.Errorf("outcomes = %v, want %v", got, want)
	}
	if got := d.deletes(); !reflect.DeepEqual(got, []string{"a", "b"}) {
		t.Errorf("deleted %v after losing the lease", got)
	}
	if r.Actions[2].Err == nil {
		t.Error("stopped step has no error")
	}
}

func TestExecuteFailureSkipsDependencies(t *testing.T) {
	// i depends on sg, sg on vpc; the i delete fails, so sg and vpc (which
	// it still uses) are skipped. Unrelated work carries on. A describe
	// failure skips the same way.
	rs := []footprint.Resource{
		res("vpc", "lagotto-vpc"), res("sg", "lagotto-sg", "vpc"), res("i", "lagotto-i", "sg"),
		res("q", "lagotto-q"),
		res("t", "lagotto-t"), res("u", "lagotto-u", "t"),
	}
	d := newDeleter(rs...)
	boom, bang := errors.New("DependencyViolation"), errors.New("throttled")
	d.deleteErr["i"] = boom
	d.describeErr["u"] = bang
	l, _, _ := claim(t)
	r, err := footprint.Execute(ctx, plan(t, rs...), footprint.ModeReap, d, l)
	if !errors.Is(err, boom) || !errors.Is(err, bang) {
		t.Fatalf("Execute = %v, want both failures", err)
	}
	want := map[string]footprint.Outcome{
		"i": footprint.OutcomeFailed, "sg": footprint.OutcomeSkipped, "vpc": footprint.OutcomeSkipped,
		"q": footprint.OutcomeDeleted, "u": footprint.OutcomeFailed, "t": footprint.OutcomeSkipped,
	}
	if got := outcomes(r); !reflect.DeepEqual(got, want) {
		t.Errorf("outcomes = %v, want %v", got, want)
	}
	for _, a := range r.Actions {
		if a.ARN == "vpc" && !strings.Contains(a.Reason, "sg depends on it and was skipped") {
			t.Errorf("vpc skip reason = %q", a.Reason)
		}
	}
	if got := d.deletes(); !reflect.DeepEqual(got, []string{"i", "q"}) {
		t.Errorf("deleted %v", got)
	}
}

func TestExecuteKeptResourceProtectsItsDependencies(t *testing.T) {
	// A user-data bucket depends on a KMS key the tool made: the key must
	// survive while the bucket does.
	bucket := res("bucket", "lagotto-results", "key")
	bucket.Class = footprint.ClassUserData
	rs := []footprint.Resource{res("key", "lagotto-key"), bucket}
	d := newDeleter(rs...)
	l, _, _ := claim(t)
	r, err := footprint.Execute(ctx, plan(t, rs...), footprint.ModeReap, d, l)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]footprint.Outcome{"bucket": footprint.OutcomeKept, "key": footprint.OutcomeSkipped}
	if got := outcomes(r); !reflect.DeepEqual(got, want) {
		t.Errorf("outcomes = %v, want %v", got, want)
	}
	if len(d.calls) != 0 {
		t.Errorf("calls = %v", d.calls)
	}
}

func TestExecuteNeverDeletesWhatIsInUse(t *testing.T) {
	// The idle teardown's invariant: nothing in use is deleted, and the rest
	// still goes. An active instance is refused (for now: in use), unread,
	// and keeps its security group, which it uses; a stack-owned function is
	// kept (for good: the stack's), and keeps its role; the unrelated queue,
	// and a policy classed residue that only a role in the plan holds, go,
	// the role first.
	inst := res("i", "lagotto-i", "sg")
	inst.Class = footprint.ClassActive
	fn := res("fn", "lagotto-fn", "fn-role")
	fn.Tags[footprint.StackNameTag] = "lagotto"
	rs := []footprint.Resource{
		res("sg", "lagotto-sg"), inst,
		res("fn-role", "lagotto-fn-role"), fn,
		res("q", "lagotto-q"),
		res("policy", "lagotto-policy"), res("role", "lagotto-role", "policy"),
	}
	for _, mode := range []footprint.Mode{footprint.ModeReport, footprint.ModeReap} {
		t.Run(string(mode), func(t *testing.T) {
			d := newDeleter(rs...)
			l, _, _ := claim(t)
			r, err := footprint.Execute(ctx, plan(t, rs...), mode, d, l)
			if err != nil {
				t.Fatalf("keeping what is in use is not an error: %v", err)
			}
			gone := footprint.OutcomeDeleted
			if mode == footprint.ModeReport {
				gone = footprint.OutcomeWouldDelete
			}
			want := map[string]footprint.Outcome{
				"i": footprint.OutcomeRefused, "sg": footprint.OutcomeSkipped,
				"fn": footprint.OutcomeKept, "fn-role": footprint.OutcomeSkipped,
				"q": gone, "role": gone, "policy": gone,
			}
			if got := outcomes(r); !reflect.DeepEqual(got, want) {
				t.Errorf("outcomes = %v, want %v", got, want)
			}
			for _, a := range r.Actions {
				switch a.ARN {
				case "i":
					if a.Reason != footprint.ReasonInUse {
						t.Errorf("active instance refused with reason %q", a.Reason)
					}
				case "fn":
					if a.Reason != footprint.StackReason("lagotto") {
						t.Errorf("stack-owned function kept with reason %q", a.Reason)
					}
				case "sg":
					if a.Reason != "i depends on it and was refused" {
						t.Errorf("sg skip reason %q", a.Reason)
					}
				}
			}
			for _, c := range d.calls {
				if strings.HasSuffix(c, " i") || strings.HasSuffix(c, " sg") || strings.HasSuffix(c, " fn") || strings.HasSuffix(c, " fn-role") {
					t.Errorf("%s: what is kept was read or deleted: %v", mode, d.calls)
					break
				}
			}
		})
	}
}

func TestExecuteReleasedStack(t *testing.T) {
	const id = "arn:aws:cloudformation:us-west-2:1:stack/lagotto/1"
	stackTags := func(m map[string]string, name, id string) map[string]string {
		m[footprint.StackNameTag], m[footprint.StackIDTag] = name, id
		return m
	}
	// retained: released as planned, and Describe says nothing of it.
	retained := res("retained", "lagotto-retained")
	retained.Tags, retained.StackReleased = stackTags(managed(), "lagotto", id), id
	// retagged: released as planned, but by the re-check another stack owns
	// it (imported into it since).
	retagged := res("retagged", "lagotto-retagged")
	retagged.Tags, retagged.StackReleased = stackTags(managed(), "lagotto", id), id
	// imported, judged: untagged as planned; by the re-check a stack owns
	// it, which Describe reports released (failed). imported: the same,
	// unreleased.
	judged, imported := res("judged", "lagotto-judged"), res("imported", "lagotto-imported")
	rs := []footprint.Resource{retained, retagged, judged, imported}
	d := newDeleter(rs...)
	for arn, l := range map[string]footprint.Resource{
		"retagged": {ARN: "retagged", Class: footprint.ClassResidue, Tags: stackTags(managed(), "ops", "arn:aws:cloudformation:us-west-2:1:stack/ops/2")},
		"judged":   {ARN: "judged", Class: footprint.ClassResidue, Tags: stackTags(managed(), "ops", "arn:aws:cloudformation:us-west-2:1:stack/ops/2"), StackReleased: "ops"},
		"imported": {ARN: "imported", Class: footprint.ClassResidue, Tags: stackTags(managed(), "ops", "arn:aws:cloudformation:us-west-2:1:stack/ops/2")},
	} {
		d.live[arn] = l
	}
	l, _, _ := claim(t)
	r, err := footprint.Execute(ctx, plan(t, rs...), footprint.ModeReap, d, l)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]footprint.Outcome{
		"retained": footprint.OutcomeDeleted, "retagged": footprint.OutcomeRefused,
		"judged": footprint.OutcomeDeleted, "imported": footprint.OutcomeRefused,
	}
	if got := outcomes(r); !reflect.DeepEqual(got, want) {
		t.Errorf("outcomes = %v, want %v", got, want)
	}
	for _, a := range r.Actions {
		if a.Outcome == footprint.OutcomeRefused && a.Reason != "changed since the plan: "+footprint.StackReason("ops") {
			t.Errorf("%s: reason %q", a.ARN, a.Reason)
		}
	}
}

func TestExecutePlannedReasonSaysMore(t *testing.T) {
	// A footprint that appends why the class applies has that reason kept;
	// one whose verdict is not Deletable's has Deletable's.
	busy := res("busy", "lagotto-busy")
	busy.Class, busy.Reason = footprint.ClassActive, "in use (active: 2 live workers)"
	data := res("data", "lagotto-data")
	data.Class, data.Reason = footprint.ClassUserData, "a results bucket"
	stale := res("stale", "lagotto-stale")
	stale.Class, stale.Deletable, stale.Reason = footprint.ClassActive, true, ""
	rs := []footprint.Resource{busy, data, stale}
	r, err := footprint.Execute(ctx, plan(t, rs...), footprint.ModeReport, newDeleter(rs...), nil)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"busy":  "in use (active: 2 live workers)",
		"data":  "class user-data is never deleted by teardown",
		"stale": footprint.ReasonInUse,
	}
	for _, a := range r.Actions {
		if a.Reason != want[a.ARN] {
			t.Errorf("%s: %s, reason %q, want %q", a.ARN, a.Outcome, a.Reason, want[a.ARN])
		}
	}
	if got := outcomes(r); got["busy"] != footprint.OutcomeRefused || got["stale"] != footprint.OutcomeRefused || got["data"] != footprint.OutcomeKept {
		t.Errorf("outcomes = %v", got)
	}
}

// refuser is a Deleter whose own re-check or delete refuses some resources.
type refuser struct {
	*fakeDeleter
	atDescribe map[string]error
	atDelete   map[string]error
}

func (r refuser) Describe(ctx context.Context, res footprint.Resource) (footprint.Resource, error) {
	if err := r.atDescribe[res.ARN]; err != nil {
		r.calls = append(r.calls, "refuse describe "+res.ARN)
		return footprint.Resource{}, err
	}
	return r.fakeDeleter.Describe(ctx, res)
}

func (r refuser) Delete(ctx context.Context, res footprint.Resource) error {
	if err := r.atDelete[res.ARN]; err != nil {
		r.calls = append(r.calls, "refuse delete "+res.ARN)
		return err
	}
	return r.fakeDeleter.Delete(ctx, res)
}

var errToolInUse = errors.New("in use")

func TestExecuteDeleterRefusal(t *testing.T) {
	// Each refused step's dependency is skipped; the refusals are neither
	// failures nor errors, and say why.
	rs := []footprint.Resource{
		res("dep1", "lagotto-dep1"), res("a", "lagotto-a", "dep1"),
		res("dep2", "lagotto-dep2"), res("b", "lagotto-b", "dep2"),
		res("c", "lagotto-c"), res("d", "lagotto-d"), res("e", "lagotto-e"),
		res("f", "lagotto-f"),
		res("ok", "lagotto-ok"),
	}
	for _, mode := range []footprint.Mode{footprint.ModeReport, footprint.ModeReap} {
		t.Run(string(mode), func(t *testing.T) {
			fd := newDeleter(rs...)
			d := refuser{fakeDeleter: fd,
				atDescribe: map[string]error{
					"a": footprint.Refuse("in use: 2 live workers"),
					// Wrapped, and with a tool's own cause.
					"c": fmt.Errorf("queue lagotto-c: %w", &footprint.RefusalError{Reason: "in use: messages in flight", Err: errToolInUse}),
					// A cause and no reason: the cause says why.
					"d": &footprint.RefusalError{Err: errToolInUse},
					// A refusal that also says not found is a refusal.
					"e": errors.Join(footprint.ErrNotFound, footprint.Refuse("held")),
					"f": &footprint.RefusalError{},
				},
				atDelete: map[string]error{"b": footprint.Refuse("in use: the proxy came back")},
			}
			l, _, _ := claim(t)
			r, err := footprint.Execute(ctx, plan(t, rs...), mode, d, l)
			if err != nil {
				t.Fatalf("a refusal is not an error: %v", err)
			}
			want := map[string]footprint.Outcome{
				"a": footprint.OutcomeRefused, "dep1": footprint.OutcomeSkipped,
				"c": footprint.OutcomeRefused, "d": footprint.OutcomeRefused,
				"e": footprint.OutcomeRefused, "f": footprint.OutcomeRefused,
			}
			if mode == footprint.ModeReap {
				// Delete runs only in reap mode, so only there does b's
				// refusal at the delete happen.
				want["b"], want["dep2"], want["ok"] = footprint.OutcomeRefused, footprint.OutcomeSkipped, footprint.OutcomeDeleted
			} else {
				want["b"], want["dep2"], want["ok"] = footprint.OutcomeWouldDelete, footprint.OutcomeWouldDelete, footprint.OutcomeWouldDelete
			}
			if got := outcomes(r); !reflect.DeepEqual(got, want) {
				t.Errorf("outcomes = %v, want %v", got, want)
			}
			reasons := map[string]string{}
			for _, a := range r.Actions {
				reasons[a.ARN] = a.Reason
				if a.Outcome == footprint.OutcomeRefused && a.Err != nil {
					t.Errorf("%s: refused step has Err %v", a.ARN, a.Err)
				}
			}
			for arn, want := range map[string]string{
				"a":    "at the re-check: in use: 2 live workers",
				"dep1": "a depends on it and was refused",
				"c":    "at the re-check: in use: messages in flight",
				"d":    "at the re-check: in use",
				"e":    "at the re-check: held",
				"f":    "at the re-check: no reason given",
			} {
				if reasons[arn] != want {
					t.Errorf("%s: reason %q, want %q", arn, reasons[arn], want)
				}
			}
			if mode == footprint.ModeReap {
				if reasons["b"] != "at the delete: in use: the proxy came back" || reasons["dep2"] != "b depends on it and was refused" {
					t.Errorf("reasons b %q, dep2 %q", reasons["b"], reasons["dep2"])
				}
				if got := fd.deletes(); !reflect.DeepEqual(got, []string{"ok"}) {
					t.Errorf("deleted %v", got)
				}
				if _, ok := fd.live["b"]; !ok {
					t.Error("b was deleted")
				}
			}
			if r.Count(footprint.OutcomeFailed) != 0 {
				t.Errorf("%d failed", r.Count(footprint.OutcomeFailed))
			}
		})
	}
}

func TestExecuteLiveActiveIsRefused(t *testing.T) {
	// A Deleter that reports the live class active, with no error, has the
	// resource refused by the guard, and its dependency kept.
	rs := []footprint.Resource{res("sg", "lagotto-sg"), res("i", "lagotto-i", "sg")}
	d := newDeleter(rs...)
	live := d.live["i"]
	live.Class = footprint.ClassActive
	d.live["i"] = live
	l, _, _ := claim(t)
	r, err := footprint.Execute(ctx, plan(t, rs...), footprint.ModeReap, d, l)
	if err != nil {
		t.Fatal(err)
	}
	if got := outcomes(r); got["i"] != footprint.OutcomeRefused || got["sg"] != footprint.OutcomeSkipped {
		t.Errorf("outcomes = %v", got)
	}
	if r.Actions[0].Reason != "changed since the plan: in use" {
		t.Errorf("reason %q", r.Actions[0].Reason)
	}
	if len(d.deletes()) != 0 {
		t.Errorf("deleted %v", d.deletes())
	}
}

func TestRefusalError(t *testing.T) {
	err := fmt.Errorf("describe: %w", &footprint.RefusalError{Reason: "held", Err: errToolInUse})
	var re *footprint.RefusalError
	if !errors.As(err, &re) || re.Reason != "held" {
		t.Fatalf("As = %v", err)
	}
	if !errors.Is(err, errToolInUse) {
		t.Error("the cause is not in the chain")
	}
	if got := err.Error(); got != "describe: footprint: refused: held: in use" {
		t.Errorf("Error() = %q", got)
	}
	if got := footprint.Refuse("in use").Error(); got != "footprint: refused: in use" {
		t.Errorf("Refuse(...).Error() = %q", got)
	}
	if got := (&footprint.RefusalError{}).Error(); got != "footprint: refused" {
		t.Errorf("empty refusal = %q", got)
	}
}

func TestResultJSONSaysWhyARefusal(t *testing.T) {
	rs := []footprint.Resource{res("a", "lagotto-a")}
	d := refuser{fakeDeleter: newDeleter(rs...), atDescribe: map[string]error{"a": footprint.Refuse("in use: 1 live worker")}}
	r, err := footprint.Execute(ctx, plan(t, rs...), footprint.ModeReport, d, nil)
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"mode":"report","tool":"lagotto","actions":[{"arn":"a","type":"AWS::SQS::Queue","name":"lagotto-a","outcome":"refused","reason":"at the re-check: in use: 1 live worker"}]}`
	if string(b) != want {
		t.Errorf("result JSON\n got %s\nwant %s", b, want)
	}
}

func TestExecuteArguments(t *testing.T) {
	p := plan(t, res("a", "lagotto-a"))
	d := newDeleter()
	l, _, _ := claim(t)
	for name, err := range map[string]error{
		"nil plan":           second(footprint.Execute(ctx, nil, footprint.ModeReport, d, nil)),
		"bad mode":           second(footprint.Execute(ctx, p, "delete", d, l)),
		"reap without lease": second(footprint.Execute(ctx, p, footprint.ModeReap, d, nil)),
		"nil deleter":        second(footprint.Execute(ctx, p, footprint.ModeReport, nil, nil)),
	} {
		if err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func second(_ *footprint.Result, err error) error { return err }

func TestExecuteCancelledContext(t *testing.T) {
	rs := []footprint.Resource{res("a", "lagotto-a"), res("b", "lagotto-b")}
	c, cancel := context.WithCancel(ctx)
	d := newDeleter(rs...)
	d.onDelete = func(string) { cancel() }
	l, _, _ := claim(t)
	r, err := footprint.Execute(c, plan(t, rs...), footprint.ModeReap, d, l)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Execute = %v", err)
	}
	if got := outcomes(r); got["a"] != footprint.OutcomeDeleted || got["b"] != footprint.OutcomeNotRun {
		t.Errorf("outcomes = %v", got)
	}
}

func TestByType(t *testing.T) {
	q := newDeleter(res("q", "lagotto-q"))
	bt := footprint.ByType{"AWS::SQS::Queue": q}
	if _, err := bt.Describe(ctx, res("q", "lagotto-q")); err != nil {
		t.Error(err)
	}
	if err := bt.Delete(ctx, res("q", "lagotto-q")); err != nil {
		t.Error(err)
	}
	role := res("r", "LagottoPoller")
	role.Type = "AWS::IAM::Role"
	if _, err := bt.Describe(ctx, role); err == nil || !strings.Contains(err.Error(), "no deleter") {
		t.Errorf("Describe of an unregistered type = %v", err)
	}
	if err := bt.Delete(ctx, role); err == nil {
		t.Error("Delete of an unregistered type succeeded")
	}
	// Through Execute, an unregistered type is a failed step, not a crash.
	p := plan(t, role)
	l, _, _ := claim(t)
	r, err := footprint.Execute(ctx, p, footprint.ModeReap, bt, l)
	if err == nil || r.Count(footprint.OutcomeFailed) != 1 {
		t.Errorf("Execute with an unregistered type = %v, %+v", err, r)
	}
}

func TestReportJSON(t *testing.T) {
	rep := footprint.NewReport(tool, "123456789012", now.In(time.FixedZone("x", 3600)))
	b, err := json.Marshal(rep)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"schema":1,"tool":"lagotto","account":"123456789012","generated_at":"2026-11-16T12:00:00Z","resources":[],"warnings":[]}`
	if string(b) != want {
		t.Errorf("empty report JSON\n got %s\nwant %s", b, want)
	}
	r := footprint.Resource{ARN: "arn:x", Type: "AWS::SQS::Queue", Region: "us-west-2", Name: "lagotto-q",
		Ownership: footprint.OwnershipTagged, Class: footprint.ClassResidue}
	b, _ = json.Marshal(r)
	want = `{"arn":"arn:x","type":"AWS::SQS::Queue","region":"us-west-2","scope":"","name":"lagotto-q","ownership":"tagged","class":"residue","deletable":false,"reason":"","depends_on":[],"tags":{}}`
	if string(b) != want {
		t.Errorf("resource JSON\n got %s\nwant %s", b, want)
	}

	r.StackReleased = "arn:aws:cloudformation:us-west-2:1:stack/lagotto/1"
	b, _ = json.Marshal(r)
	if !strings.Contains(string(b), `"stack_released":"arn:aws:cloudformation:us-west-2:1:stack/lagotto/1"`) {
		t.Errorf("resource JSON lacks stack_released: %s", b)
	}
	r.DependsOn, r.Tags, r.Deletable = []string{"arn:y"}, map[string]string{"k": "v"}, true
	rep.Resources, rep.Warnings = []footprint.Resource{r}, []string{"listing S3 failed"}
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(rep); err != nil {
		t.Fatal(err)
	}
	back, err := footprint.Decode(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(back, rep) {
		t.Errorf("round trip\n got %+v\nwant %+v", back, rep)
	}
}

func TestDecodeRejects(t *testing.T) {
	for name, in := range map[string]string{
		"not json":        `{`,
		"future schema":   `{"schema":2,"resources":[]}`,
		"no schema":       `{"resources":[]}`,
		"unknown class":   `{"schema":1,"resources":[{"arn":"a","ownership":"tagged","class":"orphan"}]}`,
		"unknown owner":   `{"schema":1,"resources":[{"arn":"a","ownership":"mine","class":"litter"}]}`,
		"bad resource":    `{"schema":1,"resources":[{"arn":7}]}`,
		"bad report type": `[]`,
	} {
		if _, err := footprint.Decode(strings.NewReader(in)); err == nil {
			t.Errorf("%s: decoded", name)
		}
	}
	if _, err := footprint.Decode(strings.NewReader(`{"schema":1,"resources":[{"arn":"a","ownership":"legacy-name","class":"user-data"}]}`)); err != nil {
		t.Errorf("valid report rejected: %v", err)
	}
}

func TestValidValues(t *testing.T) {
	for _, o := range []footprint.Ownership{footprint.OwnershipTagged, footprint.OwnershipLegacyName, footprint.OwnershipForeign} {
		if !o.Valid() {
			t.Errorf("%s invalid", o)
		}
	}
	for _, c := range []footprint.Class{footprint.ClassLitter, footprint.ClassUserData, footprint.ClassPermanent, footprint.ClassResidue, footprint.ClassActive} {
		if !c.Valid() {
			t.Errorf("%s invalid", c)
		}
	}
	if footprint.Ownership("").Valid() || footprint.Class("").Valid() {
		t.Error("empty values valid")
	}
}

func contains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}
