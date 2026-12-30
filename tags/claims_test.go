package tags_test

import (
	"reflect"
	"testing"

	"github.com/spore-host/libs/tags"
)

// The tag sets of libs#87. spawn's library stamped spawn's legacy pair on IAM
// it created for calque and lagotto, beside their spore-host:managed-by.
var (
	spawnPair = map[string]string{"spawn:managed": "true", "spawn:created-by": "spawn"}
	// calque's real-run role or profile, created through spawn's
	// CreateOrGetInstanceProfile before spawn v0.186.0.
	calqueViaSpawn = with(spawnPair, map[string]string{tags.ManagedBy: "calque", "calque:managed": "true"})
	// lagotto#341: a profile lagotto setup created through spawn's library,
	// with lagotto's legacy marker and its back-filled managed-by.
	lagotto341 = with(spawnPair, map[string]string{"lagotto:managed": "instance-profile", tags.ManagedBy: "lagotto"})
	// Two tools' legacy tags and no managed-by: two claims.
	spawnAndCalqueLegacy = with(spawnPair, map[string]string{"calque:managed": "true"})
	// spawn's managed-by beside calque's legacy tag.
	spawnWithCalqueLegacy = map[string]string{tags.ManagedBy: "spawn", "calque:managed": "true"}
)

func with(ms ...map[string]string) map[string]string {
	out := map[string]string{}
	for _, m := range ms {
		for k, v := range m {
			out[k] = v
		}
	}
	return out
}

func TestClaims(t *testing.T) {
	for _, tc := range []struct {
		name string
		t    map[string]string
		want []tags.Tool
	}{
		{"nil", nil, []tags.Tool{}},
		{"untagged", map[string]string{"Name": "x"}, []tags.Tool{}},
		{"managed-by", map[string]string{tags.ManagedBy: "lagotto"}, []tags.Tool{tags.ToolLagotto}},
		{"empty managed-by names none", map[string]string{tags.ManagedBy: ""}, []tags.Tool{}},
		{"spawn legacy", map[string]string{"spawn:managed": "true"}, []tags.Tool{tags.ToolSpawn}},
		{"spawn:managed other than true is no claim", map[string]string{"spawn:managed": "false"}, []tags.Tool{}},
		{"spawn:created-by, any value", map[string]string{"spawn:created-by": "spawn"}, []tags.Tool{tags.ToolSpawn}},
		{"lagotto legacy, any value", map[string]string{"lagotto:managed": "instance-profile"}, []tags.Tool{tags.ToolLagotto}},
		{"calque legacy", map[string]string{"calque:managed": "true"}, []tags.Tool{tags.ToolCalque}},
		{"calque:managed other than true is no claim", map[string]string{"calque:managed": "yes"}, []tags.Tool{}},
		{"one tool twice is once", spawnPair, []tags.Tool{tags.ToolSpawn}},
		// No managed-by: every legacy tag is a claim, so two tools claim it.
		{"two tools' legacy tags", spawnAndCalqueLegacy, []tags.Tool{tags.ToolCalque, tags.ToolSpawn}},
		{"three tools' legacy tags", with(spawnAndCalqueLegacy, map[string]string{"lagotto:managed": "cli"}),
			[]tags.Tool{tags.ToolCalque, tags.ToolLagotto, tags.ToolSpawn}},
		// A managed-by is the claim: no legacy tag beside it counts.
		{"managed-by wins over spawn's pair (calque)", calqueViaSpawn, []tags.Tool{tags.ToolCalque}},
		{"managed-by wins over spawn's pair (lagotto#341)", lagotto341, []tags.Tool{tags.ToolLagotto}},
		{"managed-by wins over calque's legacy tag", spawnWithCalqueLegacy, []tags.Tool{tags.ToolSpawn}},
		{"own managed-by and own legacy", map[string]string{tags.ManagedBy: "spawn", "spawn:managed": "true"}, []tags.Tool{tags.ToolSpawn}},
		{"the shared table", map[string]string{tags.ManagedBy: string(tags.ToolShared), "spawn:managed": "true"}, []tags.Tool{tags.ToolShared}},
		// An empty managed-by is none: the legacy tags count.
		{"empty managed-by and legacy tags", with(spawnAndCalqueLegacy, map[string]string{tags.ManagedBy: ""}),
			[]tags.Tool{tags.ToolCalque, tags.ToolSpawn}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tags.Claims(tc.t); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("Claims = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestClaimedByOther(t *testing.T) {
	for _, tc := range []struct {
		name  string
		t     map[string]string
		tool  tags.Tool
		other tags.Tool
		key   string
		ok    bool
	}{
		{"its own", map[string]string{tags.ManagedBy: "lagotto"}, tags.ToolLagotto, "", "", false},
		{"its own legacy", map[string]string{"lagotto:managed": "role"}, tags.ToolLagotto, "", "", false},
		{"untagged", map[string]string{}, tags.ToolLagotto, "", "", false},
		{"nil", nil, tags.ToolLagotto, "", "", false},
		{"another's managed-by", map[string]string{tags.ManagedBy: "spawn"}, tags.ToolLagotto, tags.ToolSpawn, tags.ManagedBy, true},
		{"the shared table", map[string]string{tags.ManagedBy: string(tags.ToolShared)}, tags.ToolSpawn, tags.ToolShared, tags.ManagedBy, true},
		{"another's legacy", map[string]string{"spawn:managed": "true"}, tags.ToolLagotto, tags.ToolSpawn, "spawn:managed", true},
		{"another's legacy, created-by alone", map[string]string{"spawn:created-by": "spawn"}, tags.ToolLagotto, tags.ToolSpawn, "spawn:created-by", true},
		{"another's legacy, the first key", spawnPair, tags.ToolCalque, tags.ToolSpawn, "spawn:managed", true},

		// managed-by=calque and spawn's pair: calque's alone.
		{"calque via spawn's library, for calque", calqueViaSpawn, tags.ToolCalque, "", "", false},
		{"calque via spawn's library, for spawn", calqueViaSpawn, tags.ToolSpawn, tags.ToolCalque, tags.ManagedBy, true},
		{"calque via spawn's library, for lagotto", calqueViaSpawn, tags.ToolLagotto, tags.ToolCalque, tags.ManagedBy, true},

		// managed-by=lagotto and lagotto:managed (and spawn's pair): lagotto's.
		{"lagotto's own legacy beside its managed-by", map[string]string{tags.ManagedBy: "lagotto", "lagotto:managed": "cli"},
			tags.ToolLagotto, "", "", false},
		{"lagotto#341, for lagotto", lagotto341, tags.ToolLagotto, "", "", false},
		{"lagotto#341, for spawn", lagotto341, tags.ToolSpawn, tags.ToolLagotto, tags.ManagedBy, true},

		// No managed-by, spawn's and calque's legacy tags: two claimants, so
		// each is claimed by the other (and lagotto by the first, calque).
		{"two legacy claims, for spawn", spawnAndCalqueLegacy, tags.ToolSpawn, tags.ToolCalque, "calque:managed", true},
		{"two legacy claims, for calque", spawnAndCalqueLegacy, tags.ToolCalque, tags.ToolSpawn, "spawn:managed", true},
		{"two legacy claims, for lagotto", spawnAndCalqueLegacy, tags.ToolLagotto, tags.ToolCalque, "calque:managed", true},

		// managed-by=spawn and calque:managed=true: managed-by wins, so
		// spawn's.
		{"spawn's managed-by, calque's legacy, for spawn", spawnWithCalqueLegacy, tags.ToolSpawn, "", "", false},
		{"spawn's managed-by, calque's legacy, for calque", spawnWithCalqueLegacy, tags.ToolCalque, tags.ToolSpawn, tags.ManagedBy, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			other, key, ok := tags.ClaimedByOther(tc.t, tc.tool)
			if other != tc.other || key != tc.key || ok != tc.ok {
				t.Errorf("ClaimedByOther = %q, %q, %v; want %q, %q, %v", other, key, ok, tc.other, tc.key, tc.ok)
			}
		})
	}
}

// TestClaimedByOtherBackFill is the rule for a back-fill (a tool adding its
// spore-host:* tags to a resource it found): it may tag what is its own, by
// managed-by or by its own legacy tags alone, and never what another tool
// claims.
func TestClaimedByOtherBackFill(t *testing.T) {
	for _, tc := range []struct {
		name string
		t    map[string]string
		tool tags.Tool
		may  bool
	}{
		{"its own legacy tags only", spawnPair, tags.ToolSpawn, true},
		{"its own, beside another's legacy tag", calqueViaSpawn, tags.ToolCalque, true},
		{"its own (lagotto#341)", lagotto341, tags.ToolLagotto, true},
		{"another's legacy tags only", spawnPair, tags.ToolLagotto, false},
		{"another's managed-by beside its own legacy tags", calqueViaSpawn, tags.ToolSpawn, false},
		{"its own and another's legacy tags", spawnAndCalqueLegacy, tags.ToolSpawn, false},
		{"another's managed-by beside its own legacy tag", spawnWithCalqueLegacy, tags.ToolCalque, false},
	} {
		if _, _, claimed := tags.ClaimedByOther(tc.t, tc.tool); claimed == tc.may {
			t.Errorf("%s: %s may back-fill = %v, want %v", tc.name, tc.tool, !claimed, tc.may)
		}
	}
}
