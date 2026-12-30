// Package lastmile is the lazy CLI last mile of leave-no-trace
// (spore-host/spore-host#752, libs#78): any spore.host CLI, after its main
// command, spends a few seconds checking whether something it created has been
// left behind, and resumes or removes it.
//
// The backstops (the lagotto poller, the spawn reaper, calque's reaper module)
// tear a tool down once it has been idle for the 24 h grace. Three things fall
// through them, and Run covers each:
//
//   - A teardown whose holder died. Its lifecycle lease goes stale once its
//     heartbeat is 20 min old (package lifecycle decides; see
//     lifecycle.Client.LeaseStale), and nothing resumes it until the next
//     backstop tick, if the backstop itself was not what died.
//   - Residue that outlives every scope's teardown: resources the tool shares
//     across scopes, such as lagotto's shared invoke role, and an empty
//     spore-host-lifecycle table. These may go only once no lifecycle item of
//     the tool remains in any scope. The tool lists them in Options.Residue.
//   - A tool with no backstop at all (spawn in an account without the
//     reaper). Run checks it for idleness itself, but only when the tool says
//     it can read every one of its activity signals (Options.FullVisibility);
//     a read that fails counts as activity.
//
// # Report mode
//
// Report mode (the default) computes what reap mode would do, records each
// would-action in Result.WouldDo, logs it through Options.Logf, and changes
// nothing: it makes no Deleter.Delete call and no lifecycle write. It never
// calls lifecycle.Client.Claim (which writes a lease) or Observe (which
// writes state and idleSince); it reads with lifecycle.Client.Get and
// ListItems, and plans with footprint.Execute in footprint.ModeReport, which
// calls only Deleter.Describe. Result.Did is empty.
//
// For a tool with no backstop it reports what reap mode's writes would do
// with the item as it is (an idle Observe, then a claim with the grace), and
// so never a teardown the claim would refuse. An item with a hold, a
// creator's live mark or a MarkActive younger than the mark bound is in use,
// whatever its state says (lifecycle InUse): the idle Observe records nothing
// over a live mark, and the claim refuses all three. Otherwise the grace runs
// from the idleSince stored in the item, which the idle Observe keeps and the
// claim measures; an item with none (an ACTIVE item, however long ago its
// creators ended, or none at all, with resources in the footprint) has not
// started its grace, which Observe would start now.
//
// # Reap mode
//
// Reap mode (libs#79) does it. Each Result.Did is something it did; a
// Result.WouldDo is something it found due and did not do, with why in its
// Detail ("not taken: ...").
//
//   - A teardown whose holder died is resumed: its stale lease is taken over
//     with lifecycle.Client.ClaimIfUnchanged on the item exactly as read (a
//     creator, a backstop or another last mile that changed it since wins;
//     no grace again for a TEARDOWN item, which was claimed after its grace,
//     the grace for an IDLE one). Claim itself refuses a TEARDOWN item. A
//     tool with FullVisibility has Activity read first: live, unreadable or
//     no Activity at all means no claim, and the item left as it is (its
//     idleSince and incomplete mark kept); then again under the lease.
//   - A tool with no backstop (FullVisibility) is observed as its backstop
//     would: Observe active when an activity signal is live, an idle Observe
//     (which starts the grace if nothing has) when none is, and, once the
//     item has been idle for the grace, ClaimIfUnchanged with the grace on
//     the item as Observe left it, and Activity read again under the lease
//     (live: the lease is released, activity found; unreadable: it is
//     suspended, the grace kept).
//   - The residue is removed under the global lease, once no item of the
//     tool is left in any scope: the global item, absent as judged, is
//     recorded IDLE (SetIdleIfUnchanged with an absent Expect, so a creator
//     that marked the global scope since wins) and claimed at once; every
//     region's item is read again under the lease (one back keeps the
//     residue); and the global item is finished in every case, restoring the
//     absence judged. A claim not made removes the global item again
//     (lifecycle.Client.RemoveIfUnchanged, unless a creator changed it
//     since), so that it does not keep the next run from judging the
//     residue. The lease needs the control region's table: with none, the
//     residue waits for a backstop or a creator to make it.
//   - The tool's residue marker (lifecycle.MarkResidue, libs#118: written by
//     a component of the tool, such as spawn's self-hosted reaper, that
//     finishes its global item with residue still left) is cleared under
//     that same lease once the residue is all gone, deleted by this run or
//     gone already, before the table is judged (KindClearResidueMarker).
//     With only the marker to clear, the lease is taken for it alone, the
//     residue read again under it, and nothing deleted. A marker written
//     again since it was read (lifecycle.Lease.ClearResidue compares its
//     token), one the caller may not clear (lifecycle.ProbeClearResidue),
//     or any of the residue left keeps the marker. Only a tool that lists
//     its Residue has its marker judged.
//   - An empty lifecycle table is closed with lifecycle.Client.CloseTableIfEmpty,
//     which re-checks under its sentinel that no tool's item, and no
//     tool's residue marker, is left. The
//     table is the suite's (footprint.ToolShared): no footprint plan deletes
//     it, and this is the only way it goes. The control region's table holds
//     the global lease the residue is removed under, and Run never makes a
//     table, so it is closed only after the residue, and kept while any of
//     the tool's residue is left (libs#116; see Scopes).
//
// Every delete goes through footprint.Execute in footprint.ModeReap, so it
// passes footprint.Deletable (the tool's tag, no other tool's claim, a
// registered name pattern, and the Deleter's live re-check right before it);
// a name-only legacy match is reported, never deleted. Execute heartbeats
// the lease before every delete, counts not found as success, and stops at a
// lease another caller took.
//
// # Claim only what it can finish
//
// A lease the caller cannot carry to the end blocks every creator of the
// scope (MarkActive waits on a live lease) until it goes stale, 20 min. So
// reap mode claims nothing unless each of these holds, checked in this order
// before the claim, none of them changing anything. (What reap mode writes
// before them is the idle teardown's idle Observe, which records the
// observation as the tool's backstop would and starts the grace, and the
// residue's fence, recorded once they pass and removed again if its claim is
// not made.)
//
//   - Room in the budget: at least three reserves (a quarter of the budget,
//     at most 5 s, each) for the claim, the deletes and the lease's end.
//     It is checked again after the probes, and a last time by the claim
//     itself.
//   - A footprint that loaded in full, for this tool and account, with no
//     warnings: a plan from a partial one would finish the lease over what it
//     missed. (The residue needs no footprint.)
//   - Every step of the plan would delete, is gone, or is kept for good (not
//     in use, refused, or failed at the re-check), and the Deleter, a
//     footprint.Prober, says the caller may delete each one that would
//     delete (footprint.Finishable). A delete it cannot probe
//     (footprint.ErrNoProbe: an SQS queue's, which has no dry run and no
//     conditional delete) is one it cannot tell, and claims nothing
//     (libs#119), unless the Deleter vouches for it when the claim resumes
//     the tool's own stale teardown (below, libs#121).
//   - The caller may make every lifecycle write the teardown makes on the
//     item: the claim, the heartbeats, Suspend or Release, and Finish
//     (lifecycle.Client.ProbeTeardown). Closing a table is checked the same
//     way (lifecycle.Client.ProbeClose).
//
// A Deleter may vouch for a delete it cannot probe
// (footprint.ErrNoProbeVouched, libs#121): its Delete never reports a
// refusal, or a resource its caller cannot reach, as not found, so a delete
// IAM refuses fails its step instead of reading gone, and the teardown does
// not count as complete. (calque's queue Deleter can vouch since calque#281,
// which confirms each "does not exist" against ListQueues.) The finish check
// accepts that answer (footprint.FinishableVouched) only when all of these
// hold:
//
//   - The claim resumes the tool's own stale teardown: the tool's item,
//     TEARDOWN, under a dead holder's teardown claim (not a lock). A claim
//     that starts a teardown (an idle teardown with FullVisibility, the
//     residue's fence) never does, and nor does a stale lease on an IDLE
//     item.
//   - The row passes footprint.Deletable both as planned (the footprint's
//     row and its tags) and as read live (the Deleter's Describe in the
//     plan's report-mode run, overlaid as Execute's re-check overlays it:
//     footprint.Live).
//   - The vouch is the only answer: plain ErrNoProbe, a denial, any other
//     error, and the vouch joined with another answer still claim nothing.
//
// Each row accepted so is noted before the claim ("accepted with no probe:
// ..."), and its delete says so in its Detail ("deleted with no probe: ...")
// or, if it fails, in its warning. A delete that fails then is like any
// other: the teardown does not complete, and the lease is suspended, not
// finished. Report mode sends no probe, so it cannot tell which rows the
// Deleter vouches for; for a resume of the tool's own stale TEARDOWN lease
// with a Deleter that is a footprint.Prober, each would-delete that passes
// both guards says, in its Detail, that a reap accepts it with no probe if
// its delete cannot be probed and the Deleter vouches for it.
//
// The checks are permission probes (package permission): each call the
// teardown would make, sent in a form that cannot change anything once IAM
// has let it through. A DynamoDB write goes to the real key with a condition
// that can never hold, so DynamoDB evaluates IAM for exactly that call and
// then refuses it (ConditionalCheckFailed: allowed; for the idle record's
// transaction, a cancellation whose every reason is a failed condition); EC2
// has DryRun; an IAM, scheduler or Lambda delete goes to a random name that
// cannot exist (permission.ProbeName), so its own not-found (each probe
// names the one its service answers) means allowed. IAM's refusal means
// denied, and anything else (a throttle, a network error, an answer it does
// not know, another service's not-found, a Deleter that is no Prober, no
// table to probe) means it cannot tell, and it does not claim. They need no iam:Simulate* permission and see
// the caller's real policies, including SCPs, permission boundaries and
// session policies, which a simulation does not all see.
//
// What the probes cannot see, and what happens then: a grant only on the
// tool's exact names, or one conditioned on a resource tag, fails the probe
// of a random name that the real delete would pass: the claim is refused,
// which is safe (the backstop or another caller does it). A Deny on the exact
// name or tag under a broader Allow passes the probe and refuses the real
// delete: the claim is made, the delete fails, and the lease is given back
// at once (Suspend), inside the budget, so nothing waits on it; the next
// try is a backoff away. Probes show up in CloudTrail as refused calls, and a
// failed conditional write consumes write capacity like any other.
//
// The claim itself must not leave a lease behind either. It runs in the
// budget less two reserves, a throttle tried again a pause apart, and an
// answer still in flight then is waited for one reserve more. A claim that
// did not answer with its lease in time may have applied all the same (an
// error after the write went through, such as a dropped connection; a
// refusal of its own write met by an SDK retry of one that applied; an
// answer that came late; none at all): unless it was refused on the item as
// read, the lease is looked for (lifecycle.Client.AdoptLease, only this
// Client's own) and given back, Suspend for a resume or an idle teardown and
// Finish for the residue's fence, on Run's own context uncancelled.
//
// Once claimed, a teardown never leaves a live lease behind it. The deletes,
// and the reads made again under the lease, run in the budget less the
// reserve, and the lease ends on Run's own context uncancelled, for at most
// the reserve, so a run its budget or its caller cut off still gives it
// back: Finish when every step is deleted, gone or kept; Release when nothing
// was deleted and a step was refused, or Activity reads live under the lease
// (something is in use, which restarts the grace); Suspend otherwise (IDLE,
// incomplete, its grace kept, for the backstop or a later run to resume). A
// lease lost along the way is left to its new holder. Only a lease end that
// fails three times, or a claim whose answer never came and that applied
// after the run, stays live, until it goes stale, with a warning.
//
// Options.NoTeardown lists scopes whose teardown is the tool's own (lagotto
// tears its account-wide resources down itself, with checks Run does not
// make): Run reports a stale lease there and leaves it, and makes no idle
// check, in either mode.
//
// # Never in the way
//
// Run is background hygiene, never part of the user's command:
//
//   - It returns a Result, never an error, and recovers from panics,
//     including panics in the tool's own callbacks. Every problem becomes a
//     line in Result.Warnings.
//   - It runs at most once per Options.MinInterval (6 h) for each tool,
//     account and scope, so most invocations do nothing but read a small
//     local file.
//   - It stops after Options.Budget (30 s), even if a callback ignores its
//     context. A scope it did not finish is not stamped, so a later
//     invocation picks it up where this one stopped: no sooner than
//     Options.RetryAfter (1 h) after the attempt, so an account whose check
//     never fits the budget holds one command an hour at most, not every
//     one.
//   - Due says, from the state file alone, whether Run has anything to do,
//     so a tool can skip building its clients when it has not.
//
// # The state file
//
// The rate limit lives in ~/.spore-host/lifecycle.json (Options.StatePath),
// shared by every tool. It is written atomically (a temporary file in the
// same directory, synced, then renamed over the old one) with mode 0600, in a
// directory created 0700. A file that cannot be read or parsed, or carries an
// unknown version, is reset with a warning; losing it costs at most one extra
// run. The format:
//
//	{
//	  "version": 1,
//	  "runs": {
//	    "lagotto/123456789012/us-east-1": {
//	      "last_run": "2026-11-16T12:00:00Z",
//	      "last_attempt": "2026-11-16T12:00:00Z"
//	    },
//	    "lagotto/123456789012/global": {
//	      "last_attempt": "2026-11-16T12:00:30Z",
//	      "incomplete": "budget exceeded"
//	    }
//	  }
//	}
//
// A key is tool/account/scope, where scope is a region or "global". The tool
// is part of the key because each tool's run checks only that tool's items:
// spawn's run must not suppress lagotto's. last_run is when the scope was last
// checked to the end; a scope is due when it has none, or it is at least
// MinInterval old (or in the future, after a clock change). last_attempt is
// when a run last started on it, and incomplete says why that run did not
// finish. While any scope of the tool and account is incomplete from an
// attempt less than RetryAfter old, the whole run backs off (an attempt in
// the future, after a clock change, does not count).
//
// # Scopes
//
// The scopes are Options.Regions, plus "global" if the lifecycle Client has a
// ControlRegion. Each due scope is checked for a stale lease (and, with
// FullVisibility, for idleness; but see an account-wide lease, below), and
// the lifecycle table in its region is checked for emptiness. A lock
// (lifecycle LockIfUnchanged, a backstop's short exclusion for its own
// maintenance) is not a teardown: a live one is reported and left alone,
// and a stale one is nothing to resume. The residue
// is judged in the global scope, after reading the tool's item in every
// scope, due or not: one item anywhere keeps it. So the residue check needs a
// ControlRegion, and Regions must list every region the tool can have used,
// not just the one this command touched.
//
// The control region's table is the global scope's, not its region's
// (libs#116): with a global scope, the control region's own scope does not
// check it, and the global scope checks it once, after the residue, whose
// removal needs the global lease in it. A run that stops before the global
// scope (the budget, a cancel), or in which the global scope is not due,
// leaves it for a later run. And while the residue step leaves any of the
// tool's residue (an item of the tool remains or cannot be read, the residue
// could not be planned, or a step of it was not removed: not taken, in use,
// failed), the table is kept even when it is empty, with a note: closed, it
// would leave that residue nothing to take its lease in. A residue marker
// keeps it too, any tool's, with a note naming the tool: the residue it
// records is left, and only that tool's last mile clears it. Report mode
// judges it the same way, at the same point, counting what a reap would
// delete, and the marker a reap would clear, as removed. Without a
// ControlRegion there is no global scope, and each region's table is checked
// in its own scope.
//
// Each scope plans its own rows: a footprint row's Region is its scope. A
// tool whose teardown lease is account-wide (calque's: one lease, the global
// scope's, over its IAM and its regional queues and security group) sets
// Options.AccountWideLease (libs#119), and then:
//
//   - The global scope's plan is every row of the footprint, in every
//     region, whether or not Regions lists it: for a resume and for an idle
//     teardown, in report mode and in reap mode. Each row's would-delete or
//     delete has Scope "global" and the row's own Region. Without it, a
//     resume would finish the lease over the regional rows its plan left
//     out.
//   - No region's scope plans, resumes or judges idle a teardown of its own,
//     so no row is planned twice. The tool takes no lease in a region; a
//     stale one found there is reported and left alone. A region's item is
//     still read for the residue check.
//   - Every rule above holds for the one plan as a whole. A footprint with
//     warnings claims nothing; one row in use anywhere, refused, failed, or
//     whose delete cannot be probed (unless the Deleter vouches for it and
//     the claim resumes the tool's own stale TEARDOWN lease: libs#121),
//     claims nothing; Execute heartbeats and
//     fences the lease before each delete; the budget bounds it all; and
//     with FullVisibility, Activity's global scope must read every region.
//   - The tables are judged as without it: each region's in its own scope,
//     the control region's in the global scope, after the residue. Only the
//     control region's table holds the lease. A region's table closed before
//     the global scope deletes that region's rows strands nothing, and the
//     control region's table, which holds the tool's item, is kept while the
//     lease is left (suspended, not taken), and closed last.
//   - It needs a ControlRegion: without one there is no global scope, and
//     Run tears nothing down, with a warning.
//
// # Integrating it (spawn, lagotto, calque)
//
// Call Run once per CLI invocation, after the main command has finished (or
// in a goroutine alongside it, waiting for it before exit), from the root
// command's post-run hook rather than from each subcommand. Skip it for
// commands that must stay silent or fast and for which a cleanup check makes
// no sense: completion, version, help, and the tool's own footprint and
// teardown commands. Gate it on SPORE_LASTMILE (EnvVar), read with
// ModeFromEnv (off disables it, report reports, reap reaps; unset or unknown
// is report) or, for a tool whose default is reap, ModeFromEnvDefault(ModeReap)
// (unset is reap; an unknown value is still report: a typo never reaps). A
// tool may also expose the same switch in its config file through
// libs/sporeconfig; the env var wins. Call Due first, and skip the rest
// when it says no.
//
// Pass:
//
//   - Tool, Account (from sts:GetCallerIdentity, which the command has
//     usually already made) and Regions: every region the tool has
//     resources in or is configured for, not only this command's region.
//   - Lifecycle: the tool's lifecycle.Client, with ControlRegion set.
//   - Footprint: the function behind `<tool> footprint -o json`, and its
//     Deleter and Patterns. Report mode calls only Deleter.Describe; reap
//     mode needs a Deleter that is also a footprint.Prober, or it claims
//     nothing. A Prober answers footprint.ErrNoProbeVouched only for a
//     delete it cannot probe that never reports a refusal as not found
//     (calque's queues); every other delete it cannot probe is
//     footprint.ErrNoProbe.
//   - NoTeardown: the scopes the tool tears down itself (lagotto: every
//     region, whose pollers own them, and the global scope).
//   - AccountWideLease: calque sets it, since its one teardown lease, the
//     global scope's, covers its regional queues and calque-nfs-sg too;
//     spawn and lagotto, whose leases are per scope, leave it false.
//   - Residue: lagotto passes its shared invoke role (and anything else that
//     outlives its regional teardowns); spawn and calque pass what they share
//     across scopes, or nothing.
//   - FullVisibility and Activity: spawn sets them when it runs without a
//     backstop and can read every activity signal (instances, spot requests,
//     pools, sweeps); lagotto and calque, whose backstops own idleness, leave
//     FullVisibility false.
//   - Logf: the tool's debug or verbose logger. The default discards, so a
//     user sees nothing unless they ask.
//
// Then print Result.Notice() to stderr when it is not empty, whatever the
// verbosity: it is one line, and only after a reap run that deleted
// something, so a person whose account just changed is told what went and
// how to keep it next time (libs#110). Print Result.Summary() under
// --verbose, or ignore the rest of the Result. The call must never change the command's exit code or its stdout: never return an
// error because of it, never print to stdout, and if the main command failed,
// still exit with the main command's status. Something like:
//
//	func lastMile(ctx context.Context, cfg aws.Config, account string) {
//		mode := lastmile.ModeFromEnv()
//		if ok, _ := lastmile.Due(lastmile.Options{Tool: tags.ToolLagotto, Account: account, Mode: mode}); !ok {
//			return
//		}
//		res := lastmile.Run(ctx, lastmile.Options{
//			Tool:      tags.ToolLagotto,
//			Account:   account,
//			Regions:   configuredRegions(cfg),
//			Lifecycle: lifecycleClient(cfg),
//			Footprint: func(ctx context.Context) (*footprint.Report, error) { return inventory(ctx, cfg) },
//			Deleter:   deleter(cfg),
//			Patterns:  namePatterns,
//			Residue:   sharedResidue(account),
//			Mode:      mode,
//			Logf:      debugLog.Printf,
//		})
//		debugLog.Print(res.Summary())
//		if n := res.Notice(); n != "" {
//			fmt.Fprintln(os.Stderr, n)
//		}
//	}
package lastmile
