package lastmile

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/spore-host/libs/footprint"
	"github.com/spore-host/libs/lifecycle"
	"github.com/spore-host/libs/tags"
)

// Defaults for Options.
const (
	DefaultBudget      = 30 * time.Second
	DefaultMinInterval = 6 * time.Hour
	DefaultGrace       = 24 * time.Hour
	// DefaultRetryAfter is how long a run the budget cut off backs off.
	DefaultRetryAfter = time.Hour
)

// EnvVar is the environment variable that switches the last mile: off,
// report or reap. Unset means report.
const EnvVar = "SPORE_LASTMILE"

// Mode is how Run acts on what it finds.
type Mode string

// Modes. The zero Mode is ModeReport.
const (
	// ModeOff: Run does nothing.
	ModeOff Mode = "off"
	// ModeReport: Run reports what it would do and changes nothing.
	ModeReport Mode = "report"
	// ModeReap: Run does it (libs#79), but only what the caller's own
	// credentials can carry to the end (see the package doc, "Reap mode").
	ModeReap Mode = "reap"
)

// ParseMode parses an EnvVar value. Empty is ModeReport; case and
// surrounding space are ignored.
func ParseMode(s string) (Mode, error) {
	switch m := Mode(strings.ToLower(strings.TrimSpace(s))); m {
	case "":
		return ModeReport, nil
	case ModeOff, ModeReport, ModeReap:
		return m, nil
	default:
		return ModeReport, fmt.Errorf("lastmile: %s=%q: want off, report or reap", EnvVar, s)
	}
}

// ModeFromEnv returns the mode EnvVar selects. An unset or unknown value is
// ModeReport, which changes nothing.
func ModeFromEnv() Mode { return ModeFromEnvDefault(ModeReport) }

// ModeFromEnvDefault is ModeFromEnv for a tool whose default is def: an unset
// or empty EnvVar is def (ModeReport if def is not a Mode), so a tool that
// has switched its last mile to reap passes ModeReap, and SPORE_LASTMILE=off
// or report still turns it down. An unknown value is ModeReport, whatever
// def is: a typo never reaps.
func ModeFromEnvDefault(def Mode) Mode {
	v, ok := os.LookupEnv(EnvVar)
	if !ok || strings.TrimSpace(v) == "" {
		switch def {
		case ModeOff, ModeReport, ModeReap:
			return def
		}
		return ModeReport
	}
	m, _ := ParseMode(v)
	return m
}

// Options configures Run. Tool, Account, Regions and Lifecycle are required;
// without them Run skips, with a warning.
type Options struct {
	// Tool is the tool whose leftovers to check.
	Tool tags.Tool
	// Account is the AWS account the caller's credentials are in.
	Account string
	// Regions are every region the tool may have resources or lifecycle items
	// in. The residue check reads the tool's item in each of them. With
	// AccountWideLease, the global scope plans every region's rows whether or
	// not it is listed here, and Regions decides only which regions' items
	// are read and which tables are checked.
	Regions []string

	// Lifecycle reads the lease table. Set its ControlRegion, or the global
	// scope and the residue check are skipped.
	Lifecycle *lifecycle.Client

	// Footprint is the tool's own inventory (the function behind
	// `<tool> footprint -o json`). Run calls it at most once, and only if a
	// scope needs a plan. Its Report must be for Tool and Account.
	Footprint func(ctx context.Context) (*footprint.Report, error)
	// Deleter re-reads resources while planning (Describe), and in reap mode
	// deletes them. Reap mode deletes only with a Deleter that is a
	// footprint.Prober, which says before anything is claimed whether the
	// caller may delete each resource; with any other, nothing is claimed.
	// A delete the Prober cannot probe claims nothing, unless it vouches
	// for it (footprint.ErrNoProbeVouched) and the claim resumes the tool's
	// own stale teardown (see the package doc, libs#121).
	// Without one, plans are made from the Footprint as it stands, and each
	// would-action says it was not re-checked.
	Deleter footprint.Deleter
	// Patterns are the tool's resource name patterns (footprint.Deletable).
	Patterns []footprint.NamePattern
	// Residue are resources that outlive every scope's teardown (lagotto's
	// shared invoke role, ...). They are judged removable only once no
	// lifecycle item of Tool remains in any scope, and removed under the
	// global lease. While any of them is left, the control region's table,
	// which holds that lease, is kept (libs#116).
	Residue []footprint.Resource
	// NoTeardown are scopes Run never tears down, in either mode: the tool
	// tears them down itself, outside Run (lagotto's pollers their regions,
	// and its account-wide teardown the global scope). Run still reads their
	// items (the residue check needs them) and checks their tables, but it
	// never resumes, claims or plans a teardown of them, and does not judge
	// them idle.
	NoTeardown []string
	// AccountWideLease says the tool's teardown lease is account-wide: the
	// global scope's lease is the only one it takes, and it covers every row
	// of the Footprint, in every region, not only the global ones (calque's,
	// libs#119). The global scope's plan (a resume's or an idle teardown's,
	// in either mode) is then the whole footprint, and no region's scope
	// resumes, plans or judges idle a teardown of its own, so no row is
	// planned twice: a region's item of the tool is still read (the residue
	// check needs it), and otherwise left alone. Every table is judged as
	// without it. It needs the lifecycle Client's ControlRegion; without one
	// there is no global scope, and Run tears nothing down, with a warning.
	AccountWideLease bool

	// FullVisibility says that Activity reads every one of the tool's
	// activity signals, so Run may judge the tool idle itself. Set it only
	// for a tool with no backstop. When false, the idle check is skipped.
	FullVisibility bool
	// Activity reports whether any of the tool's activity signals in scope
	// (a region or lifecycle.ScopeGlobal) is live. An error counts as
	// active. Required when FullVisibility is set. With AccountWideLease it
	// is called for lifecycle.ScopeGlobal only, and must read the tool's
	// activity in every region.
	Activity func(ctx context.Context, scope string) (bool, error)

	// Mode is ModeReport if empty.
	Mode Mode
	// Grace is how long a tool must be idle before teardown. Default 24 h.
	Grace time.Duration

	// Now is the clock for the rate limit and the grace. Default time.Now.
	// (Lease staleness, and whether an item is in use and since when it has
	// been idle, are the lifecycle Client's call, on its own clock and mark
	// bound.)
	Now func() time.Time
	// StatePath is the rate-limit state file. Default DefaultStatePath().
	StatePath string
	// Budget bounds the whole run. Default 30 s.
	Budget time.Duration
	// MinInterval is how often each scope is checked at most. Default 6 h.
	MinInterval time.Duration
	// RetryAfter is how long Run backs off after a run its budget cut off:
	// no scope of Tool in Account is checked again until then. Default 1 h.
	RetryAfter time.Duration

	// Logf receives one line per would-action, note and warning. Default:
	// discard.
	Logf func(format string, args ...any)
}

// Kind is what a would-action does.
type Kind string

// Kinds of Action.
const (
	// KindResumeTeardown: take over a stale teardown lease and continue its
	// plan.
	KindResumeTeardown Kind = "resume-teardown"
	// KindIdleTeardown: claim a tool idle for the grace and tear it down.
	KindIdleTeardown Kind = "idle-teardown"
	// KindDelete: delete one resource, as part of a teardown or as residue.
	KindDelete Kind = "delete"
	// KindCloseTable: delete an empty spore-host-lifecycle table
	// (lifecycle.Client.CloseTableIfEmpty).
	KindCloseTable Kind = "close-table"
	// KindClearResidueMarker: remove the tool's residue marker
	// (lifecycle.ResidueKey) under the global lease, once the residue it
	// records is gone (libs#118). Target is the marker's key, Region the
	// control region.
	KindClearResidueMarker Kind = "clear-residue-marker"
)

// Action is one thing Run would do (Result.WouldDo) or did (Result.Did).
type Action struct {
	Kind Kind `json:"kind"`
	// Scope is the lifecycle scope it belongs to (a region or "global").
	Scope string `json:"scope,omitempty"`
	// Region is where the target is: a region, or "global" for IAM.
	Region string `json:"region,omitempty"`
	// Target is the lifecycle item key, the resource ARN or the table name.
	Target string `json:"target"`
	// Type and Name describe a resource, for KindDelete.
	Type string `json:"type,omitempty"`
	Name string `json:"name,omitempty"`
	// Detail says why.
	Detail string `json:"detail,omitempty"`
}

func (a Action) String() string {
	var s string
	switch a.Kind {
	case KindResumeTeardown:
		s = "resume teardown of " + a.Target
	case KindIdleTeardown:
		s = "claim and tear down " + a.Target
	case KindDelete:
		s = "delete " + a.Type + " " + a.Target
	case KindCloseTable:
		s = "close table " + a.Target + " in " + a.Region
	case KindClearResidueMarker:
		s = "clear residue marker " + a.Target + " in " + a.Region
	default:
		s = string(a.Kind) + " " + a.Target
	}
	if a.Detail != "" {
		s += " (" + a.Detail + ")"
	}
	return s
}

// Result is what Run found and did.
type Result struct {
	Mode    Mode      `json:"mode"`
	Tool    tags.Tool `json:"tool"`
	Account string    `json:"account"`
	// Ran is false when Run did nothing: disabled, rate-limited or
	// misconfigured. SkippedReason says which.
	Ran           bool   `json:"ran"`
	SkippedReason string `json:"skipped_reason,omitempty"`
	// WouldDo is, in report mode, every action Run would take in reap mode.
	// In reap mode it is what Run judged due but did not do: the finish
	// check refused it, or too little of the budget was left, and Detail
	// says why ("not taken: ...").
	WouldDo []Action `json:"would_do"`
	// Did is every action Run took: a lease claimed (resume-teardown,
	// idle-teardown), a resource deleted, a residue marker cleared
	// (KindClearResidueMarker), a table closed. Always empty in report mode.
	Did []Action `json:"did"`
	// Notes are what Run checked and left alone, and why.
	Notes []string `json:"notes"`
	// Warnings are every error Run met. None of them is fatal.
	Warnings []string      `json:"warnings"`
	Duration time.Duration `json:"duration"`
	// Grace is the grace Run judged idleness by (Options.Grace, defaulted),
	// for Notice. Zero when Run skipped before reading its options.
	Grace time.Duration `json:"grace,omitempty"`
}

// Summary is a one-line account of the run, for a debug or verbose log.
func (r Result) Summary() string {
	mode := strings.ToUpper(string(r.Mode))
	if mode == "" {
		mode = strings.ToUpper(string(ModeReport))
	}
	s := fmt.Sprintf("lastmile %s tool=%s account=%s", mode, r.Tool, r.Account)
	if !r.Ran {
		return s + " skipped: " + r.SkippedReason
	}
	s += fmt.Sprintf(" would=%d", len(r.WouldDo))
	if len(r.Did) > 0 {
		s += fmt.Sprintf(" did=%d", len(r.Did))
	}
	if len(r.Warnings) > 0 {
		s += fmt.Sprintf(" warnings=%d", len(r.Warnings))
	}
	return s + fmt.Sprintf(" in %s", r.Duration.Round(time.Millisecond))
}

// noticeNames is how many names Notice lists before "and N more".
const noticeNames = 5

// Notice is the one line a tool prints to stderr after a run that deleted
// something, whatever its verbosity (libs#110): a person whose account just
// changed is told what went and how to stop it. It is NoticeLine over
// Removed, and "" for every other run: report mode, a skipped or blocked
// run, a run that only claimed a lease, and one that deleted nothing.
func (r Result) Notice() string {
	if r.Mode != ModeReap {
		return ""
	}
	return NoticeLine(r.Tool, r.Grace, r.Removed())
}

// Removed names, in order, what the run removed: each resource deleted
// (KindDelete; its Name, else its Target) and each lifecycle table closed
// (KindCloseTable; "<table> (<region>)"). NoticeLine drops repeats. A tool
// that deletes more of its own beside Run (lagotto's account-wide teardown)
// appends those names and passes the lot to NoticeLine.
func (r Result) Removed() []string {
	var names []string
	for _, a := range r.Did {
		switch a.Kind {
		case KindDelete:
			if a.Name != "" {
				names = append(names, a.Name)
			} else {
				names = append(names, a.Target)
			}
		case KindCloseTable:
			names = append(names, a.Target+" ("+a.Region+")")
		}
	}
	return names
}

// NoticeLine is the notice for tool's last mile having removed names after
// grace of idleness (DefaultGrace when not positive), "" when names is
// empty. Each name is counted and listed once; at most five are listed, then
// "and N more". Every tool's last mile prints it the same way, so spawn,
// calque and lagotto match:
//
//	lagotto: removed 2 unused lagotto resources (idle 24h): lagotto-instance-role, lagotto-cli-user; set SPORE_LASTMILE=report to keep them
func NoticeLine(tool tags.Tool, grace time.Duration, names []string) string {
	var list []string
	seen := map[string]bool{}
	for _, n := range names {
		if n != "" && !seen[n] {
			seen[n] = true
			list = append(list, n)
		}
	}
	if len(list) == 0 {
		return ""
	}
	count := len(list)
	more := ""
	if count > noticeNames {
		more = fmt.Sprintf(" and %d more", count-noticeNames)
		list = list[:noticeNames]
	}
	noun := "resources"
	if count == 1 {
		noun = "resource"
	}
	if grace <= 0 {
		grace = DefaultGrace
	}
	return fmt.Sprintf("%s: removed %d unused %s %s (idle %s): %s%s; set %s=report to keep them",
		tool, count, tool, noun, graceText(grace), strings.Join(list, ", "), more, EnvVar)
}

// graceText is d in hours when it is whole hours ("24h"), else as
// time.Duration prints it.
func graceText(d time.Duration) string {
	if d%time.Hour == 0 {
		return fmt.Sprintf("%dh", d/time.Hour)
	}
	return d.String()
}

// errBudget is the cause of the budget context.
var errBudget = errors.New("lastmile: time budget spent")

// Run checks the tool's leftovers in Account (see the package doc), and
// reports what it would do (report mode) or does it (reap mode). It never
// returns an error and never panics: every problem is a line in
// Result.Warnings. It returns within about Options.Budget.
func Run(ctx context.Context, o Options) (res Result) {
	start := time.Now()
	r := &runner{o: o, res: &res}
	defer func() {
		if p := recover(); p != nil {
			// Not r.warn: the panic may have come from Logf.
			res.Warnings = append(res.Warnings, fmt.Sprintf("lastmile: internal error (recovered): %v", p))
		}
		res.Duration = time.Since(start)
	}()
	res.Tool, res.Account = o.Tool, o.Account
	r.run(ctx)
	return res
}

type runner struct {
	o   Options
	res *Result

	// reap: this run deletes (ModeReap).
	reap bool
	// parent is Run's own context, and deadline the end of the budget: the
	// lease's end (Finish, Suspend, Release) runs on parent, uncancelled,
	// for at most the reserve (reserve), so a run cut off by its
	// budget still gives its lease back.
	parent   context.Context
	deadline time.Time

	footprintDone bool
	footprint     *footprint.Report
	footprintErr  string
	tablesChecked map[string]bool
	// controlRegion is the region of the global scope's items when the
	// global scope is among the scopes: its table is the global scope's to
	// judge (table), not that region's own.
	controlRegion string
	// residueLeft says why the global scope's residue step left some of the
	// tool's residue ("" when none is left, or the tool has none): the
	// control region's table is then kept (table).
	residueLeft string
	// markerGoes: in report mode, the residue step found the residue gone
	// and would clear the tool's residue marker (libs#118), so the control
	// region's table is judged without it, as a reap would leave it.
	markerGoes bool
}

func (r *runner) logf(format string, args ...any) {
	if r.o.Logf != nil {
		r.o.Logf(format, args...)
	}
}

func (r *runner) warn(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	r.res.Warnings = append(r.res.Warnings, msg)
	r.logf("lastmile: warning: %s", msg)
}

func (r *runner) note(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	r.res.Notes = append(r.res.Notes, msg)
	r.logf("lastmile: %s", msg)
}

func (r *runner) would(a Action) {
	r.res.WouldDo = append(r.res.WouldDo, a)
	r.logf("lastmile: would %s", a)
}

func (r *runner) did(a Action) {
	r.res.Did = append(r.res.Did, a)
	r.logf("lastmile: did %s", a)
}

func (r *runner) skip(why string) {
	r.res.SkippedReason = why
	r.logf("lastmile: skipped: %s", why)
}

func (r *runner) now() time.Time {
	if r.o.Now != nil {
		return r.o.Now().UTC()
	}
	return time.Now().UTC()
}

// defaults fills in o's defaults, and reports what is missing.
func defaults(o *Options) []string {
	var missing []string
	if o.Tool == "" {
		missing = append(missing, "Tool")
	}
	if o.Account == "" {
		missing = append(missing, "Account")
	}
	if o.Grace <= 0 {
		o.Grace = DefaultGrace
	}
	if o.Budget <= 0 {
		o.Budget = DefaultBudget
	}
	if o.MinInterval <= 0 {
		o.MinInterval = DefaultMinInterval
	}
	if o.RetryAfter <= 0 {
		o.RetryAfter = DefaultRetryAfter
	}
	return missing
}

func (r *runner) run(parent context.Context) {
	o := &r.o
	switch o.Mode {
	case "", ModeReport:
		o.Mode = ModeReport
	case ModeOff:
		r.res.Mode = ModeOff
		r.skip("disabled (" + EnvVar + "=off)")
		return
	case ModeReap:
		r.reap = true
	default:
		r.warn("unknown mode %q; running in report mode, which changes nothing", o.Mode)
		o.Mode = ModeReport
	}
	r.res.Mode = o.Mode

	missing := defaults(o)
	r.res.Grace = o.Grace
	if len(o.Regions) == 0 {
		missing = append(missing, "Regions")
	}
	if o.Lifecycle == nil {
		missing = append(missing, "Lifecycle")
	}
	if len(missing) > 0 {
		r.warn("not configured: %s missing", strings.Join(missing, ", "))
		r.skip("not configured: " + strings.Join(missing, ", ") + " missing")
		return
	}
	if parent.Err() != nil {
		r.skip("context already done: " + parent.Err().Error())
		return
	}
	if o.StatePath == "" {
		p, err := DefaultStatePath()
		if err != nil {
			r.warn("%v", err)
			r.skip("no state file: cannot rate-limit")
			return
		}
		o.StatePath = p
	}

	scopes := r.scopes()
	if len(scopes) == 0 {
		r.skip("no usable region")
		return
	}
	if scopes[len(scopes)-1] == lifecycle.ScopeGlobal {
		r.controlRegion, _ = o.Lifecycle.RegionFor(lifecycle.ScopeGlobal)
	}

	st, err := loadState(o.StatePath)
	if err != nil {
		r.warn("%v", err)
	}
	now := r.now()
	if why, backingOff := st.backoff(string(o.Tool), o.Account, now, o.RetryAfter); backingOff {
		r.skip(why)
		return
	}
	dueScopes, next := st.dueScopes(string(o.Tool), o.Account, scopes, now, o.MinInterval)
	if len(dueScopes) == 0 {
		r.skip(fmt.Sprintf("rate-limited: every scope was checked within %s; next due %s", o.MinInterval, next.Format(time.RFC3339)))
		return
	}

	r.res.Ran = true
	ctx, cancel := context.WithTimeoutCause(parent, o.Budget, errBudget)
	defer cancel()
	r.parent = parent
	r.deadline, _ = ctx.Deadline()
	var unfinished []string
	for _, sc := range dueScopes {
		key := stateKey(string(o.Tool), o.Account, sc)
		rec := st.Runs[key]
		if ctx.Err() != nil {
			unfinished = append(unfinished, sc)
			continue
		}
		rec.LastAttempt = now
		r.scope(ctx, sc, scopes)
		if err := ctx.Err(); err != nil {
			rec.Incomplete = stopReason(ctx)
			unfinished = append(unfinished, sc)
		} else {
			rec.LastRun, rec.Incomplete = now, ""
		}
		st.Runs[key] = rec
	}
	if len(unfinished) > 0 {
		r.warn("%s before %s were checked to the end; they run again after %s", stopReason(ctx), strings.Join(unfinished, ", "), o.RetryAfter)
	}
	if err := saveState(o.StatePath, st); err != nil {
		r.warn("%v", err)
	}
}

func staleDetail(l *lifecycle.LeaseInfo) string {
	d := fmt.Sprintf("lease held by %s went stale; last heartbeat %s", l.Owner, l.Heartbeat.Format(time.RFC3339))
	if l.Step != "" {
		d += fmt.Sprintf(", at step %q", l.Step)
	}
	return d
}

func stopReason(ctx context.Context) string {
	if errors.Is(context.Cause(ctx), errBudget) {
		return "budget exceeded"
	}
	return "cancelled"
}

// scopes returns the regions, deduplicated, then lifecycle.ScopeGlobal if the
// Client has a control region.
func (r *runner) scopes() []string {
	out, bad := scopesOf(r.o)
	for _, reg := range bad {
		r.warn("ignoring region %q", reg)
	}
	if len(out) > 0 && out[len(out)-1] == lifecycle.ScopeGlobal {
		return out
	}
	if len(r.o.Residue) > 0 {
		r.warn("residue not judged: the lifecycle Client has no ControlRegion, so the global scope cannot be read")
	} else if !r.o.AccountWideLease {
		r.note("global scope skipped: the lifecycle Client has no ControlRegion")
	}
	if r.o.AccountWideLease {
		r.warn("%s's account-wide lease not checked (AccountWideLease): the lifecycle Client has no ControlRegion, "+
			"so the global scope that holds it cannot be read, and no region's scope tears anything down", r.o.Tool)
	}
	return out
}

// scopesOf is o's scopes (its regions, deduplicated, then
// lifecycle.ScopeGlobal if its Client has a control region), and the regions
// it ignores.
func scopesOf(o Options) (out, bad []string) {
	seen := map[string]bool{}
	for _, reg := range o.Regions {
		switch {
		case reg == "" || reg == lifecycle.ScopeGlobal || strings.Contains(reg, "#"):
			bad = append(bad, reg)
		case !seen[reg]:
			seen[reg] = true
			out = append(out, reg)
		}
	}
	if o.Lifecycle != nil {
		if _, err := o.Lifecycle.RegionFor(lifecycle.ScopeGlobal); err == nil {
			out = append(out, lifecycle.ScopeGlobal)
		}
	}
	return out, bad
}

// noTeardown reports whether sc is one of Options.NoTeardown.
func (r *runner) noTeardown(sc string) bool {
	for _, s := range r.o.NoTeardown {
		if s == sc {
			return true
		}
	}
	return false
}

// notHere says why Run tears nothing down in sc itself, or is "" when it
// may: the tool tears sc down itself (NoTeardown), or sc is a region whose
// rows the tool's account-wide lease covers (AccountWideLease), so that only
// the global scope plans them.
func (r *runner) notHere(sc string) string {
	switch {
	case r.noTeardown(sc):
		return fmt.Sprintf("%s tears this scope down itself (NoTeardown)", r.o.Tool)
	case r.o.AccountWideLease && sc != lifecycle.ScopeGlobal:
		return fmt.Sprintf("%s's teardown lease is account-wide: the global scope plans this region's rows (AccountWideLease)", r.o.Tool)
	}
	return ""
}

// scope checks one scope.
func (r *runner) scope(ctx context.Context, sc string, all []string) {
	o := &r.o
	key := lifecycle.ItemKey(o.Tool, sc)
	it, ok, err := call2(ctx, func() (lifecycle.Item, bool, error) { return o.Lifecycle.Get(ctx, o.Tool, sc) })
	// A lock (lifecycle LockIfUnchanged, LeaseInfo.Kind "lock") is a
	// backstop's short exclusion for its own maintenance, not a teardown: a
	// live one is left alone, and a stale one is nothing to resume.
	lock := ok && it.Lease != nil && it.Lease.Kind != ""
	notHere := r.notHere(sc)
	switch {
	case err != nil:
		r.warn("read %s: %v", key, err)
	case lock && !o.Lifecycle.LeaseStale(it):
		r.note("%s: locked by %s for its maintenance (heartbeat %s), not a teardown; left alone", key, it.Lease.Owner, it.Lease.Heartbeat.Format(time.RFC3339))
	case lock && notHere != "":
		r.note("%s: a lock by %s went stale (heartbeat %s), not a teardown: nothing to resume; %s",
			key, it.Lease.Owner, it.Lease.Heartbeat.Format(time.RFC3339), notHere)
	case lock && !o.FullVisibility:
		r.note("%s: a lock by %s went stale (heartbeat %s), not a teardown: nothing to resume; idle check skipped: "+
			"%s has a backstop or cannot read every activity signal (FullVisibility is false)", key, it.Lease.Owner, it.Lease.Heartbeat.Format(time.RFC3339), o.Tool)
	case lock:
		r.note("%s: a lock by %s went stale (heartbeat %s), not a teardown: nothing to resume", key, it.Lease.Owner, it.Lease.Heartbeat.Format(time.RFC3339))
		r.idle(ctx, sc, it, ok)
	case ok && it.Lease != nil && o.Lifecycle.LeaseStale(it) && notHere != "":
		r.note("%s: %s; left alone: %s", key, staleDetail(it.Lease), notHere)
	case ok && it.Lease != nil && o.Lifecycle.LeaseStale(it):
		r.resume(ctx, sc, it)
	case ok && it.Lease != nil:
		r.note("%s: teardown in progress by %s (heartbeat %s); left alone", key, it.Lease.Owner, it.Lease.Heartbeat.Format(time.RFC3339))
	case notHere != "":
		r.note("%s: idle check skipped: %s", key, notHere)
	case !o.FullVisibility:
		r.note("%s: idle check skipped: %s has a backstop or cannot read every activity signal (FullVisibility is false)", key, o.Tool)
	default:
		r.idle(ctx, sc, it, ok)
	}

	// The residue before the table: it is removed under the global lease,
	// which lives in the control region's table, and a reap of it finishes
	// the global item, which can leave that table empty (libs#116).
	if sc == lifecycle.ScopeGlobal && ctx.Err() == nil {
		r.residueLeft = r.residue(ctx, all)
	}
	if ctx.Err() == nil {
		r.table(ctx, sc)
	}
}

// resume handles a teardown whose holder died (a stale lease that is not a
// lock): in report mode it reports what a resume would delete, and in reap
// mode it resumes it, if the caller can finish it.
func (r *runner) resume(ctx context.Context, sc string, it lifecycle.Item) {
	a := Action{
		Kind:   KindResumeTeardown,
		Scope:  sc,
		Region: sc,
		Target: lifecycle.ItemKey(r.o.Tool, sc),
		Detail: staleDetail(it.Lease),
	}
	if !r.reap {
		r.would(a)
		if r.ownStaleTeardown(it) {
			r.planVouchable(ctx, sc, r.scopeResources(ctx, sc))
			return
		}
		r.plan(ctx, sc, r.scopeResources(ctx, sc))
		return
	}
	r.resumeReap(ctx, sc, it, a)
}

// idle is the idle check of a tool with no backstop: in report mode, what
// Observe and Claim would do, worked out from Get and the tool's Activity
// (it reports what their writes would do with the item as it is, and so
// never a teardown that Claim would refuse); in reap mode, those writes.
func (r *runner) idle(ctx context.Context, sc string, it lifecycle.Item, exists bool) {
	o := &r.o
	key := lifecycle.ItemKey(o.Tool, sc)
	if o.Activity == nil {
		r.warn("%s: idle check skipped: FullVisibility is set but Activity is nil", key)
		return
	}
	active, err := call1(ctx, func() (bool, error) { return o.Activity(ctx, sc) })
	if err != nil {
		r.warn("%s: activity read failed, counted as active: %v", key, err)
		active = true
	}
	if exists && len(it.Holds) > 0 {
		r.note("%s: held by %v; counted as active", key, it.Holds)
		return
	}
	if active {
		if r.reap && err == nil {
			r.observeActive(ctx, sc)
		}
		r.note("%s: active; nothing to tear down", key)
		return
	}
	// What reap mode does (libs#79): an idle Observe, then Claim with the
	// grace. The idle Observe records nothing over a creator's live mark,
	// and Claim refuses one, and a MarkActive younger than the mark bound.
	// Otherwise Observe leaves the item IDLE with the idleSince stored in
	// it, or with one of now when it has none (an ACTIVE item, however long
	// ago its creators ended, or no item), and Claim measures the grace from
	// that.
	var idleSince time.Time
	if exists {
		if why := inUseBy(o.Lifecycle, it); why != "" {
			r.note("%s: in use: %s; nothing to tear down", key, why)
			return
		}
		idleSince = it.IdleSince
	}
	if !exists && len(r.scopeResources(ctx, sc)) == 0 {
		r.note("%s: no lifecycle item and nothing in the footprint", key)
		return
	}
	if r.reap {
		r.idleReap(ctx, sc)
		return
	}
	if idleSince.IsZero() {
		r.note("%s: idle; Observe would start the %s grace now (report mode does not write it)", key, o.Grace)
		return
	}
	idleFor := max(r.now().Sub(idleSince), 0)
	if idleFor < o.Grace {
		r.note("%s: idle for %s of the %s grace", key, idleFor.Round(time.Minute), o.Grace)
		return
	}
	r.would(Action{
		Kind:   KindIdleTeardown,
		Scope:  sc,
		Region: sc,
		Target: key,
		Detail: fmt.Sprintf("idle since %s, %s; grace %s", idleSince.Format(time.RFC3339), idleFor.Round(time.Minute), o.Grace),
	})
	r.plan(ctx, sc, r.scopeResources(ctx, sc))
}

// inUseBy describes a creator's mark or MarkActive on the item that is live
// by the Client's mark bound (lifecycle InUse), which the idle Observe or
// Claim refuses, or is "" when none is.
func inUseBy(lc *lifecycle.Client, it lifecycle.Item) string {
	at := func(t time.Time) string { return t.UTC().Format(time.RFC3339) }
	for _, m := range it.Marks {
		switch {
		case !lc.InUse(lifecycle.Item{Marks: []lifecycle.MarkInfo{m}, ActiveAt: it.ActiveAt}, 0):
		case m.At.IsZero():
			return "a creator's mark with no time, aged from the activation at " + at(it.ActiveAt) + ", is live"
		default:
			return "a creator's mark from " + at(m.At) + " is live"
		}
	}
	if lc.InUse(lifecycle.Item{PulseAt: it.PulseAt}, 0) {
		return "a creator marked it active at " + at(it.PulseAt)
	}
	return ""
}

// table reports an empty lifecycle table in the scope's region, once per
// region, and in reap mode closes it.
//
// The control region's table holds the global lease, under which the
// residue is removed (residueReap), and the last mile never makes a table.
// So while the global scope is among the scopes, that table is the global
// scope's to judge, after the residue, and not its own region's, whose scope
// comes first (libs#116); and it is kept while the residue step left any of
// the tool's residue (residueLeft). A run that stops before the global scope
// leaves it unjudged, as does one in which the global scope is not due.
//
// A residue marker (libs#118, any tool's) is an item, so it keeps the table
// too, with a note naming its tool: that tool's residue is left, and its
// last mile needs the lease in this table to remove it.
func (r *runner) table(ctx context.Context, sc string) {
	region, err := r.o.Lifecycle.RegionFor(sc)
	if err != nil || r.tablesChecked[region] {
		return
	}
	if sc != lifecycle.ScopeGlobal && region == r.controlRegion {
		return
	}
	if r.tablesChecked == nil {
		r.tablesChecked = map[string]bool{}
	}
	r.tablesChecked[region] = true
	items, exists, err := call2(ctx, func() ([]lifecycle.Item, bool, error) { return r.o.Lifecycle.ListItems(ctx, region) })
	if sc == lifecycle.ScopeGlobal && r.markerGoes {
		items = withoutMarker(items, r.o.Tool)
	}
	toolItems, markers := splitMarkers(items)
	switch {
	case err != nil:
		r.warn("list %s in %s: %v", lifecycle.TableName, region, err)
	case !exists:
	case len(items) == 0 && sc == lifecycle.ScopeGlobal && r.residueLeft != "":
		r.note("%s in %s kept: %s's residue is left (%s), and removing it takes the global lease, which lives in this table",
			lifecycle.TableName, region, r.o.Tool, r.residueLeft)
	case len(items) == 0:
		a := Action{Kind: KindCloseTable, Scope: sc, Region: region, Target: lifecycle.TableName,
			Detail: "no tool item left; CloseTableIfEmpty re-checks under its sentinel"}
		if r.reap {
			r.closeTable(ctx, a)
			return
		}
		r.would(a)
	case toolItems == 0:
		r.note("%s in %s kept: it holds %s: the tool's last mile clears it once that residue is gone, under the global lease, which lives in this table (libs#118)",
			lifecycle.TableName, region, markers)
	case markers != "":
		r.note("%s in %s holds %d tool item(s) and %s; kept", lifecycle.TableName, region, toolItems, markers)
	default:
		r.note("%s in %s holds %d tool item(s); kept", lifecycle.TableName, region, toolItems)
	}
}

// withoutMarker is items without tool's residue marker.
func withoutMarker(items []lifecycle.Item, tool tags.Tool) []lifecycle.Item {
	var out []lifecycle.Item
	for _, it := range items {
		if it.ResidueOf != tool {
			out = append(out, it)
		}
	}
	return out
}

// splitMarkers counts the tool items of items, and names its residue
// markers' tools ("the residue marker of spawn"; "" for none).
func splitMarkers(items []lifecycle.Item) (int, string) {
	var tools []string
	n := 0
	for _, it := range items {
		if it.ResidueOf != "" {
			tools = append(tools, string(it.ResidueOf))
			continue
		}
		n++
	}
	switch len(tools) {
	case 0:
		return n, ""
	case 1:
		return n, "the residue marker of " + tools[0]
	}
	sort.Strings(tools)
	return n, "the residue markers of " + strings.Join(tools, ", ")
}

// residue reports the tool's residue as removable once no lifecycle item of
// the tool remains in any scope, and in reap mode removes it. It says why
// any of the residue is left after it ("" for none, and for a tool with no
// residue): an item of the tool remains (or cannot be read), the residue
// could not be planned, or a step of it was not removed (in report mode: one
// a reap would not remove).
//
// And the tool's residue marker (libs#118, lifecycle.MarkResidue), read
// before the residue is: once every step of the residue's plan is gone (or
// kept for good), or deleted, the marker is cleared, under the global lease,
// before the table is judged (residueReap); in report mode that is reported
// (KindClearResidueMarker). While any of the residue is left, the marker is
// kept, and so is the table that holds it. Only a tool that lists its
// Residue has its marker judged: with none listed, nothing says the residue
// is gone, and a marker the tool's other components wrote is left to them.
func (r *runner) residue(ctx context.Context, all []string) string {
	o := &r.o
	if len(o.Residue) == 0 {
		return ""
	}
	if why := r.itemLeft(ctx, all, "residue kept"); why != "" {
		return why
	}
	mk := r.marker(ctx)
	if r.reap {
		return r.residueReap(ctx, all, mk)
	}
	p, out := r.planned(ctx, lifecycle.ScopeGlobal, o.Residue)
	if out == nil {
		return "its plan could not be made"
	}
	r.reportRows(lifecycle.ScopeGlobal, p, out, "")
	left := residueLeftBy(out)
	switch {
	case mk == nil:
	case left == "":
		r.would(r.markerAction(mk, "the residue is gone, or would be; a reap clears the marker under the global lease"))
		r.markerGoes = true
	default:
		r.markerKept(mk, left)
	}
	return left
}

// marker is the tool's residue marker (libs#118), read in the control
// region, or nil for none. One it cannot read is nil too, with a warning:
// it is then not cleared, and the table check, which lists every item,
// still finds it.
func (r *runner) marker(ctx context.Context) *lifecycle.Residue {
	mk, ok, err := call2(ctx, func() (lifecycle.Residue, bool, error) { return r.o.Lifecycle.GetResidue(ctx, r.o.Tool) })
	switch {
	case err != nil:
		r.warn("residue marker not judged: read %s: %v", lifecycle.ResidueKey(r.o.Tool), err)
		return nil
	case !ok:
		return nil
	}
	return &mk
}

// markerAction is the clear of mk, with detail.
func (r *runner) markerAction(mk *lifecycle.Residue, detail string) Action {
	return Action{Kind: KindClearResidueMarker, Scope: lifecycle.ScopeGlobal, Region: r.controlRegion,
		Target: lifecycle.ResidueKey(mk.Tool), Detail: detail}
}

// markerKept notes that mk stays, with the residue left.
func (r *runner) markerKept(mk *lifecycle.Residue, left string) {
	r.note("residue marker %s kept: the residue is left (%s)", lifecycle.ResidueKey(mk.Tool), left)
}

// itemLeft says which lifecycle item of the tool remains in any of all, or
// that one could not be read, with a note (prefixed why) or a warning; ""
// when none remains.
func (r *runner) itemLeft(ctx context.Context, all []string, why string) string {
	o := &r.o
	for _, sc := range all {
		key := lifecycle.ItemKey(o.Tool, sc)
		it, ok, err := call2(ctx, func() (lifecycle.Item, bool, error) { return o.Lifecycle.Get(ctx, o.Tool, sc) })
		if err != nil {
			r.warn("residue not judged: read %s: %v", key, err)
			return "read " + key + ": " + err.Error()
		}
		if ok {
			r.note("%s: %s remains (state %s)", why, key, it.State)
			return key + " remains"
		}
	}
	return ""
}

// residueLeftBy names the residue's steps that out leaves ("" for none):
// each one not deleted, gone or kept for good, and, in report mode, not one
// that would delete (a reap removes it).
func residueLeftBy(out *footprint.Result) string {
	var left []string
	for _, a := range out.Actions {
		switch {
		case a.Outcome == footprint.OutcomeDeleted, a.Outcome == footprint.OutcomeGone, a.Outcome == footprint.OutcomeKept,
			a.Outcome == footprint.OutcomeWouldDelete && out.Mode == footprint.ModeReport:
		default:
			left = append(left, stepName(a))
		}
	}
	return strings.Join(left, ", ")
}

// stepName is a step's resource (its Name, else its ARN) and outcome.
func stepName(a footprint.Action) string {
	name := a.Name
	if name == "" {
		name = a.ARN
	}
	return name + " " + string(a.Outcome)
}

// scopeResources returns the footprint's resources a teardown in scope
// plans (plans), loading the footprint the first time.
func (r *runner) scopeResources(ctx context.Context, sc string) []footprint.Resource {
	if !r.footprintDone {
		r.footprintDone = true
		r.footprint = r.loadFootprint(ctx)
	}
	if r.footprint == nil {
		return nil
	}
	var out []footprint.Resource
	for _, res := range r.footprint.Resources {
		if r.plans(sc, res) {
			out = append(out, res)
		}
	}
	return out
}

// plans reports whether a teardown in sc plans res. A footprint resource's
// Region is its region, or "global" for IAM and other account-wide
// resources: the same values as the scopes, and each scope plans its own.
// With AccountWideLease the global scope plans every resource, whatever its
// region, and a region's scope none (libs#119): one plan, under the one
// lease that covers them all.
func (r *runner) plans(sc string, res footprint.Resource) bool {
	if r.o.AccountWideLease {
		return sc == lifecycle.ScopeGlobal
	}
	return res.Region == sc
}

// loadFootprint calls the tool's Footprint, and returns its report if it is
// for this tool and account. Why it returned none, or why the one it returned
// is incomplete (its warnings), is kept in footprintErr: reap mode claims
// nothing on a footprint it cannot trust to list everything.
func (r *runner) loadFootprint(ctx context.Context) *footprint.Report {
	o := &r.o
	if o.Footprint == nil {
		r.footprintErr = "no Footprint"
		r.note("no Footprint: plans list no resources")
		return nil
	}
	rep, err := call1(ctx, func() (*footprint.Report, error) { return o.Footprint(ctx) })
	switch {
	case err != nil:
		r.footprintErr = "the footprint failed: " + err.Error()
		r.warn("footprint: %v", err)
		return nil
	case rep == nil:
		r.footprintErr = "the footprint returned no report"
		r.warn("footprint: no report")
		return nil
	case rep.Tool != o.Tool || rep.Account != o.Account:
		r.footprintErr = "the footprint is for another tool or account"
		r.warn("footprint: report is for %s in %q, not %s in %q; ignored", rep.Tool, rep.Account, o.Tool, o.Account)
		return nil
	}
	for _, w := range rep.Warnings {
		r.warn("footprint: %s", w)
	}
	if len(rep.Warnings) > 0 {
		r.footprintErr = "the footprint is incomplete: " + strings.Join(rep.Warnings, "; ")
	}
	return rep
}

// deleter is the Options' Deleter, or asPlanned without one.
func (r *runner) deleter() (footprint.Deleter, string) {
	if r.o.Deleter == nil {
		return asPlanned{}, "not re-checked live: no Deleter"
	}
	return r.o.Deleter, ""
}

// plan works out, with footprint.Execute in report mode, which of resources
// a teardown in sc would delete, and reports it.
func (r *runner) plan(ctx context.Context, sc string, resources []footprint.Resource) {
	if len(resources) == 0 {
		r.note("%s: no resources to plan", sc)
		return
	}
	p, out := r.planned(ctx, sc, resources)
	if out == nil {
		return
	}
	r.reportRows(sc, p, out, "")
}

// planVouchable is plan for a resume of the tool's own stale teardown
// (ownStaleTeardown), in report mode, which sends no probe (libs#121). A
// reap of it may delete with no probe a row whose delete the Deleter cannot
// probe but vouches for (footprint.ErrNoProbeVouched), once the row passes
// vouchFor. Which rows the Deleter vouches for only its CanDelete says, so
// each would-delete that passes vouchFor says, in its Detail, that a reap
// accepts it on such a vouch. With no Deleter, or one that is no
// footprint.Prober, a reap claims nothing, and the rows say nothing of it.
func (r *runner) planVouchable(ctx context.Context, sc string, resources []footprint.Resource) {
	if _, ok := r.o.Deleter.(footprint.Prober); !ok {
		r.plan(ctx, sc, resources)
		return
	}
	if len(resources) == 0 {
		r.note("%s: no resources to plan", sc)
		return
	}
	p, out, seen := r.plannedLive(ctx, sc, resources)
	if out == nil {
		return
	}
	accept := vouchFor(p, seen)
	r.reportRowsEach(sc, p, out, func(res footprint.Resource) string {
		if accept(res) != nil {
			return ""
		}
		return "if its delete cannot be probed, a reap that resumes this stale teardown accepts it with no probe when " + vouchedIf
	})
}

// planned is the plan of resources and its footprint.Execute in report mode
// (which calls only Describe), or nil (with a warning) if it could not be
// made.
func (r *runner) planned(ctx context.Context, sc string, resources []footprint.Resource) (*footprint.Plan, *footprint.Result) {
	p, out, _ := r.plannedLive(ctx, sc, resources)
	return p, out
}

// plannedLive is planned, and what each Describe of its report-mode run
// returned: the live state the plan was judged by (vouchFor re-checks it).
func (r *runner) plannedLive(ctx context.Context, sc string, resources []footprint.Resource) (*footprint.Plan, *footprint.Result, *described) {
	o := &r.o
	seen := &described{}
	p, err := footprint.NewPlan(o.Tool, o.Patterns, resources)
	if err != nil {
		r.warn("%s: plan: %v", sc, err)
		return nil, nil, seen
	}
	d, _ := r.deleter()
	rd := recording{Deleter: d, seen: seen}
	// ModeReport, always, with no lease: Execute then calls only Describe.
	out, err := call1(ctx, func() (*footprint.Result, error) {
		return footprint.Execute(ctx, p, footprint.ModeReport, rd, nil)
	})
	if out == nil {
		r.warn("%s: plan: %v", sc, err)
		return p, nil, seen
	}
	return p, out, seen
}

// reportRows records a report-mode plan: a would-delete for each step that
// would delete (with extra appended to its detail), a warning for each that
// failed, and a note for the rest.
func (r *runner) reportRows(sc string, p *footprint.Plan, out *footprint.Result, extra string) {
	r.reportRowsEach(sc, p, out, func(footprint.Resource) string { return extra })
}

// reportRowsEach is reportRows with each would-delete's extra detail from
// extra, called with the step's planned Resource ("" for none).
func (r *runner) reportRowsEach(sc string, p *footprint.Plan, out *footprint.Result, extra func(footprint.Resource) string) {
	_, base := r.deleter()
	for i, a := range out.Actions {
		res := p.Steps[i].Resource
		switch a.Outcome {
		case footprint.OutcomeWouldDelete:
			detail := base
			if x := extra(res); x != "" {
				detail = joinDetail(detail, x)
			}
			r.would(Action{Kind: KindDelete, Scope: sc, Region: res.Region, Target: a.ARN, Type: a.Type, Name: a.Name, Detail: detail})
		case footprint.OutcomeFailed:
			r.warn("%s: %s: %s: %v", sc, a.ARN, a.Reason, a.Err)
		default:
			r.note("%s: %s: %s (%s)", sc, a.ARN, a.Outcome, a.Reason)
		}
	}
}

// asPlanned is the Deleter used when the tool gives none: Describe reports
// the resource as planned, and Delete refuses. It is no footprint.Prober, so
// reap mode claims nothing with it.
type asPlanned struct{}

func (asPlanned) Describe(_ context.Context, r footprint.Resource) (footprint.Resource, error) {
	return r, nil
}

func (asPlanned) Delete(context.Context, footprint.Resource) error {
	return errors.New("lastmile: no Deleter")
}

// call1 runs fn in a goroutine and returns its result, or ctx's error as soon
// as ctx is done, so that a callback that ignores its context cannot hold Run
// past its budget. A panic in fn becomes an error.
func call1[T any](ctx context.Context, fn func() (T, error)) (T, error) {
	v, _, err := call2(ctx, func() (T, struct{}, error) {
		v, err := fn()
		return v, struct{}{}, err
	})
	return v, err
}

func call2[A, B any](ctx context.Context, fn func() (A, B, error)) (A, B, error) {
	type result struct {
		a   A
		b   B
		err error
	}
	ch := make(chan result, 1)
	go func() {
		var res result
		defer func() {
			if p := recover(); p != nil {
				res = result{err: fmt.Errorf("panic: %v", p)}
			}
			ch <- res
		}()
		res.a, res.b, res.err = fn()
	}()
	select {
	case res := <-ch:
		return res.a, res.b, res.err
	case <-ctx.Done():
		var a A
		var b B
		return a, b, context.Cause(ctx)
	}
}
