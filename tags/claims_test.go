package tags_test

import (
	"reflect"
	"testing"

	"github.com/spore-host/libs/tags"
)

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
		// lagotto#341: spawn's legacy pair, lagotto's legacy marker and
		// lagotto's back-filled ManagedBy.
		{"lagotto#341", map[string]string{"spawn:managed": "true", "spawn:created-by": "spawn",
			"lagotto:managed": "instance-profile", tags.ManagedBy: "lagotto"}, []tags.Tool{tags.ToolLagotto, tags.ToolSpawn}},
		{"one tool twice is once", map[string]string{tags.ManagedBy: "spawn", "spawn:managed": "true"}, []tags.Tool{tags.ToolSpawn}},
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
		ok    bool
	}{
		{"its own", map[string]string{tags.ManagedBy: "lagotto"}, tags.ToolLagotto, "", false},
		{"its own legacy", map[string]string{"lagotto:managed": "role"}, tags.ToolLagotto, "", false},
		{"untagged", map[string]string{}, tags.ToolLagotto, "", false},
		{"another's managed-by", map[string]string{tags.ManagedBy: "spawn"}, tags.ToolLagotto, tags.ToolSpawn, true},
		{"the shared table", map[string]string{tags.ManagedBy: string(tags.ToolShared)}, tags.ToolSpawn, tags.ToolShared, true},
		{"another's legacy", map[string]string{"spawn:managed": "true"}, tags.ToolLagotto, tags.ToolSpawn, true},
		{"lagotto#341, for lagotto", map[string]string{"spawn:managed": "true", "lagotto:managed": "x", tags.ManagedBy: "lagotto"},
			tags.ToolLagotto, tags.ToolSpawn, true},
		{"lagotto#341, for spawn", map[string]string{"spawn:managed": "true", "lagotto:managed": "x", tags.ManagedBy: "lagotto"},
			tags.ToolSpawn, tags.ToolLagotto, true},
		{"spawn's library for calque, for calque", map[string]string{"spawn:managed": "true", "spawn:created-by": "spawn", tags.ManagedBy: "calque"},
			tags.ToolCalque, tags.ToolSpawn, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			other, ok := tags.ClaimedByOther(tc.t, tc.tool)
			if other != tc.other || ok != tc.ok {
				t.Errorf("ClaimedByOther = %q, %v; want %q, %v", other, ok, tc.other, tc.ok)
			}
		})
	}
}
