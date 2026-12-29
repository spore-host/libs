package lastmile_test

import (
	"strings"
	"testing"
	"time"

	"github.com/spore-host/libs/lastmile"
	"github.com/spore-host/libs/tags"
)

// TestNotice (libs#110): one line, only for a reap run that deleted
// something; each name once, at most five, the rest counted.
func TestNotice(t *testing.T) {
	del := func(name, arn string) lastmile.Action {
		return lastmile.Action{Kind: lastmile.KindDelete, Target: arn, Name: name}
	}
	claim := lastmile.Action{Kind: lastmile.KindIdleTeardown, Target: "tool#lagotto#global"}
	for _, tc := range []struct {
		name string
		res  lastmile.Result
		want string
	}{
		{"report mode", lastmile.Result{Mode: lastmile.ModeReport, Tool: tags.ToolLagotto,
			WouldDo: []lastmile.Action{del("a", "arn:a")}}, ""},
		{"off", lastmile.Result{Mode: lastmile.ModeOff, Tool: tags.ToolLagotto}, ""},
		{"reap, only a claim", lastmile.Result{Mode: lastmile.ModeReap, Tool: tags.ToolLagotto,
			Did: []lastmile.Action{claim}}, ""},
		{"reap, nothing done", lastmile.Result{Mode: lastmile.ModeReap, Tool: tags.ToolLagotto, Ran: true}, ""},
		{"one resource", lastmile.Result{Mode: lastmile.ModeReap, Tool: tags.ToolLagotto, Grace: 24 * time.Hour,
			Did: []lastmile.Action{claim, del("lagotto-instance-role", "arn:aws:iam::1:role/lagotto-instance-role")}},
			"lagotto: removed 1 unused lagotto resource (idle 24h): lagotto-instance-role; set SPORE_LASTMILE=report to keep them"},
		{"no name falls back to the ARN; a table is named with its region; the default grace", lastmile.Result{
			Mode: lastmile.ModeReap, Tool: tags.ToolSpawn,
			Did: []lastmile.Action{del("", "arn:x"), {Kind: lastmile.KindCloseTable, Target: "spore-host-lifecycle", Region: "us-west-2"}}},
			"spawn: removed 2 unused spawn resources (idle 24h): arn:x, spore-host-lifecycle (us-west-2); set SPORE_LASTMILE=report to keep them"},
		{"a grace that is not whole hours", lastmile.Result{Mode: lastmile.ModeReap, Tool: tags.ToolCalque, Grace: 90 * time.Minute,
			Did: []lastmile.Action{del("q", "arn:q")}},
			"calque: removed 1 unused calque resource (idle 1h30m0s): q; set SPORE_LASTMILE=report to keep them"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.res.Notice(); got != tc.want {
				t.Errorf("Notice() =\n  %q\nwant\n  %q", got, tc.want)
			}
		})
	}

	t.Run("seven names, one twice", func(t *testing.T) {
		r := lastmile.Result{Mode: lastmile.ModeReap, Tool: tags.ToolLagotto}
		for _, n := range []string{"a", "b", "c", "a", "d", "e", "f", "g"} {
			r.Did = append(r.Did, del(n, "arn:"+n))
		}
		got := r.Notice()
		if !strings.Contains(got, "removed 7 unused lagotto resources") || !strings.Contains(got, ": a, b, c, d, e and 2 more;") {
			t.Errorf("Notice() = %q", got)
		}
	})

	t.Run("NoticeLine: another teardown's names added, blanks and repeats dropped", func(t *testing.T) {
		r := lastmile.Result{Mode: lastmile.ModeReap, Tool: tags.ToolLagotto,
			Did: []lastmile.Action{{Kind: lastmile.KindCloseTable, Target: "spore-host-lifecycle", Region: "us-east-1"}}}
		names := append(r.Removed(), "lagotto-instance-role", "", "lagotto-instance-role")
		want := "lagotto: removed 2 unused lagotto resources (idle 24h): spore-host-lifecycle (us-east-1), lagotto-instance-role; set SPORE_LASTMILE=report to keep them"
		if got := lastmile.NoticeLine(tags.ToolLagotto, 0, names); got != want {
			t.Errorf("NoticeLine() =\n  %q\nwant\n  %q", got, want)
		}
		if got := lastmile.NoticeLine(tags.ToolLagotto, 0, []string{""}); got != "" {
			t.Errorf("NoticeLine of no names = %q", got)
		}
	})
}
