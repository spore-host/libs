package lifecycle

import "time"

// The reader's judgement (lagotto#340). Writers only add and remove what
// keeps an item in use (a creator's mark, a hold, a lease, a MarkActive
// pulse) and stamp when they did; none of them sets an item IDLE as a side
// effect. Whether an item is in use, and since when it has been idle,
// follows from what it holds and those times alone, so an item a writer
// could not finish with (a failed MarkDone, a lost reply, a creator that
// died) ages out by itself. The state field is kept for older readers; for
// new ones these two are authoritative. A backstop or an actor judges an
// item with them, then acts only as judged: SetIdleIfUnchanged and
// ClaimIfUnchanged with ExpectOf the item it judged.
//
// Older clients share the table (libs#96). One of v0.55.0 records no time:
// its activation sets ACTIVE and bumps the epoch, and leaves lastActivityAt
// as it was. InUse takes such an item for in use until an idle write ends
// it, and IdleSince never dates its idleness before the idle write that did:
// every activation, of every version, removes the stored idleSince, which
// IdleSince never undercuts.

// InUse reports whether the item, as read, is in use at now. It is, while
// any of these holds:
//
//   - a live lease is on it: a heartbeat at or after now minus
//     DefaultStaleAfter, at the stored millisecond precision (the one test
//     LeaseStale and the writes' noLiveLease condition use);
//   - a hold is on it;
//   - a creator mark on it is younger than markBound (an older one is a
//     creator that died). A mark with no readable time is measured from the
//     item's ActiveAt (the activation that wrote it), and is dead outright
//     when the item has none;
//   - its last MarkActive (PulseAt) is younger than markBound;
//   - it is ACTIVE from a write with no times: its State or Epoch is not
//     what the last write of this package stamped (StampState, StampEpoch),
//     so an older client activated it since, and nothing can age that. A
//     backstop's idle Observe, which sees every activity signal, ends it.
//
// An absent item (the zero Item) is not in use.
func InUse(it Item, now time.Time, markBound time.Duration) bool {
	return inUse(it, now, boundOr(markBound, DefaultMarkBound), DefaultStaleAfter)
}

// boundOr is markBound, or def for none (<= 0).
func boundOr(markBound, def time.Duration) time.Duration {
	if markBound <= 0 {
		return def
	}
	return markBound
}

// IdleSince is when the item, not in use at now, stopped being in use: the
// latest of
//
//   - LastActivityAt (a mark added or removed, a hold added or removed, a
//     MarkActive, an active Observe, an ActivateIfUnchanged, a Release, and
//     an idle Observe that ended what no time on the item recorded);
//   - each mark's time (for one with none, as InUse measures it) plus
//     markBound, and PulseAt plus markBound;
//   - the lease's heartbeat plus DefaultStaleAfter;
//   - the stored IdleSince: when the item was first recorded idle since its
//     last activation (an idle Observe or SetIdleIfUnchanged, of any
//     version). Every activation of every version (MarkActive, Mark,
//     AddHold), every active Observe, every ActivateIfUnchanged and every
//     Release removes it, so it is never earlier than an activation an
//     older client recorded no time for (libs#96): a v0.55.0 MarkActive
//     leaves lastActivityAt as it was, and a v0.56.0 or v0.57.0 idle write
//     that then stamps the state makes the item timed again.
//
// So an item recorded IDLE is idle from no earlier than its first idle
// record since its last activation, as Claim (and ClaimIfUnchanged with a
// grace) also require, and never earlier than any creator's mark.
//
// It is the zero time for an item in use, and for one with no time at all
// (an absent item): callers compare now.Sub(IdleSince(...)) with their grace
// only after InUse is false, and a zero time is idle for any grace.
func IdleSince(it Item, now time.Time, markBound time.Duration) time.Time {
	return idleSince(it, now, boundOr(markBound, DefaultMarkBound), DefaultStaleAfter)
}

// InUse is the package's InUse with the Client's own clock and StaleAfter:
// only the Client methods judge a lease's staleness as this Client's writes
// do (the package functions use DefaultStaleAfter). A bound of 0 or less is
// the Client's own MarkBound.
func (c *Client) InUse(it Item, markBound time.Duration) bool {
	return inUse(it, c.now(), boundOr(markBound, c.o.MarkBound), c.o.StaleAfter)
}

// IdleSince is the package's IdleSince with the Client's own clock and
// StaleAfter.
func (c *Client) IdleSince(it Item, markBound time.Duration) time.Time {
	return idleSince(it, c.now(), boundOr(markBound, c.o.MarkBound), c.o.StaleAfter)
}

// untimed reports whether the item's state was last written by a client that
// stamps nothing (one older than the stamps).
func untimed(it Item) bool {
	return it.State != "" && (it.StampState != it.State || it.StampEpoch != it.Epoch)
}

// markAt is when a mark is aged from: its own time, or, for one with no
// readable time, the item's ActiveAt (zero when it has none: dead outright).
// Not LastActivityAt: unrelated writes keep refreshing it, which would keep
// such a mark from ever ageing out.
func markAt(it Item, m MarkInfo) time.Time {
	if !m.At.IsZero() {
		return m.At
	}
	return it.ActiveAt
}

// liveMark reports whether a creator mark on the item is younger than
// markBound (markAt).
func liveMark(it Item, now time.Time, markBound time.Duration) bool {
	for _, m := range it.Marks {
		if at := markAt(it, m); !at.IsZero() && now.Sub(at) < markBound {
			return true
		}
	}
	return false
}

func inUse(it Item, now time.Time, markBound, staleAfter time.Duration) bool {
	switch {
	case it.Lease != nil && leaseLive(it.Lease.stored(), now, staleAfter):
		return true
	case len(it.Holds) > 0, liveMark(it, now, markBound):
		return true
	case !it.PulseAt.IsZero() && now.Sub(it.PulseAt) < markBound:
		return true
	}
	return it.State == StateActive && untimed(it)
}

func idleSince(it Item, now time.Time, markBound, staleAfter time.Duration) time.Time {
	if inUse(it, now, markBound, staleAfter) {
		return time.Time{}
	}
	latest := it.LastActivityAt
	later := func(t time.Time) {
		if t.After(latest) {
			latest = t
		}
	}
	for _, m := range it.Marks {
		if at := markAt(it, m); !at.IsZero() {
			later(at.Add(markBound))
		}
	}
	if !it.PulseAt.IsZero() {
		later(it.PulseAt.Add(markBound))
	}
	if it.Lease != nil && !it.Lease.Heartbeat.IsZero() {
		later(it.Lease.Heartbeat.Add(staleAfter))
	}
	// Whoever recorded it idle, and whatever the stamps say since: only
	// activations remove it (libs#96).
	later(it.IdleSince)
	return latest
}
