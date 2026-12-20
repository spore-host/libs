package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"github.com/spore-host/libs/tags"
)

// Observe records what a backstop saw this tick: active is true when any of
// tool's activity signals in scope is live. Only a component that can see
// every activity signal of the tool may call it.
//
// A hold on the tool counts as activity whatever active says. When the tool is
// active, Observe sets state=ACTIVE and removes idleSince and any lease (so a
// teardown in progress loses its lease and stops at its next Step). When it is
// idle, Observe sets state=IDLE and, if not already set, idleSince=now,
// conditional on the epoch it read: if a creator ran MarkActive in between,
// nothing is written and the fresh item is returned. A teardown holding a live
// lease is left alone, and so is an item with a creator mark younger than
// Options.MarkBound (a creator the backstop cannot see is running): an idle
// Observe then records nothing. Older marks (creators that died) are removed
// along with ACTIVE. An active Observe stamps lastActivityAt every time. An
// idle one stamps it when it ends what no time on the item records (a mark
// it removes, an older client's ACTIVE, IDLE or TEARDOWN: endedAt), so that
// a reader of any version dates the item's idleness from no earlier than
// that (libs#96). Observe creates the table and the item if they do not
// exist.
//
// It returns the item as it now stands and how long the tool has been idle.
// While the table is being deleted (a live closer's sentinel) it returns
// ErrTableClosing at once; observe again on the next tick. A stale sentinel
// (older than Options.StaleAfter, its closer dead or stalled, or one with no
// time: see CloseTableIfEmpty) Observe removes, as MarkActive and
// SetIdleIfUnchanged do, and observes again at once. One that is back is
// removed once more and observed past after one Options.PollInterval; a third
// is ErrTableClosing. So a sentinel adds at most one PollInterval to an
// Observe.
func (c *Client) Observe(ctx context.Context, tool tags.Tool, scope string, active bool) (Item, time.Duration, error) {
	o, err := c.ObserveDetail(ctx, tool, scope, active)
	return o.Item, o.IdleFor, err
}

// Observation is what one Observe did.
type Observation struct {
	// Item is the item as it now stands, and IdleFor how long the tool has
	// been idle (Observe's results).
	Item    Item
	IdleFor time.Duration
	// MadeItem: this call created the item (it was absent when the write
	// that made it read it). MadeTable: this call created the table.
	MadeItem, MadeTable bool
}

// ObserveDetail is Observe, and says what of the item and the table this
// call made itself, for a backstop that must undo only its own writes (one
// that finds its scope torn down under it). On an error, the Observation
// still says what the call made before it failed.
func (c *Client) ObserveDetail(ctx context.Context, tool tags.Tool, scope string, active bool) (Observation, error) {
	var o Observation
	a, region, key, err := c.target(tool, scope)
	if err != nil {
		return o, err
	}
	start := c.now()
	missing, cleared := 0, 0
	for {
		closing, made, err := c.observeOnce(ctx, a, key, tool, scope, active)
		o.MadeItem = o.MadeItem || made
		var it Item
		if err == nil && closing == nil {
			it, _, err = c.get(ctx, a, key)
		}
		if isNotFound(err) {
			// No table, or it was deleted under us: create it and observe
			// again. One that is ready but still refuses the write is
			// waited for (tableSettling, libs#103).
			notFound := err
			missing++
			madeTable, err := c.ensureTableMade(ctx, a, region, tool, scope, start)
			o.MadeTable = o.MadeTable || madeTable
			if err != nil {
				return o, err
			}
			if err := c.tableSettling(ctx, start, missing); err != nil {
				return o, fmt.Errorf("lifecycle: observe %s: %w (%w)", key, notFound, err)
			}
			continue
		}
		if closing != nil && c.sentinelStale(closing.item, c.now()) && cleared < 2 {
			// A closer that died left it (libs#88): remove it and observe
			// again, at once the first time and a poll later the second.
			// Each clear counts toward the bound; one that finds a live
			// closer's sentinel in its place is ErrTableClosing at once.
			cleared++
			clear, err := c.clearStaleSentinel(ctx, a, c.now())
			switch {
			case err != nil && retryable(err):
				// The table is still closing, as far as this call knows: the
				// next one tries again.
				return o, fmt.Errorf("lifecycle: observe %s: %w (%w)", key, ErrTableClosing, err)
			case err != nil:
				return o, fmt.Errorf("lifecycle: observe %s: %w", key, err)
			}
			if clear {
				if cleared > 1 {
					if err := c.again(ctx); err != nil {
						return o, fmt.Errorf("lifecycle: observe %s: %w", key, err)
					}
				}
				start = c.now() // a table's wait counts from here
				continue
			}
		}
		if closing != nil {
			err = ErrTableClosing
		}
		if err != nil {
			return o, fmt.Errorf("lifecycle: observe %s: %w", key, err)
		}
		o.Item, o.IdleFor = it, it.IdleFor(c.now())
		return o, nil
	}
}

// activeStampFresh is how recent an active Observe leaves lastActivityAt
// alone, when only the stamp would change.
const activeStampFresh = time.Minute

// observeOnce runs one observation. It returns a non-nil *blocked (a
// "sentinel") when the closing sentinel cancelled the write: the table is
// closing; and made, when its write created the item.
func (c *Client) observeOnce(ctx context.Context, a API, key string, tool tags.Tool, scope string, active bool) (closing *blocked, made bool, err error) {
	it, exists, err := c.get(ctx, a, key)
	if err != nil {
		return nil, false, err
	}
	now := c.now()
	vals := map[string]types.AttributeValue{":tool": s(string(tool)), ":scope": s(scope)}
	var upd, cond string
	var nm map[string]string
	if active || len(it.Holds) > 0 {
		if exists && it.State == StateActive && !untimed(it) && it.Lease == nil && it.IdleSince.IsZero() && !it.Incomplete &&
			!it.LastActivityAt.IsZero() && now.Sub(it.LastActivityAt) < activeStampFresh {
			// Only the stamp would change, and it is fresh: no write (a
			// reader's IdleSince is off by under activeStampFresh).
			return nil, false, nil
		}
		// Recorded otherwise, so a reader's IdleSince counts from the last
		// activity seen.
		nm = names(attrState, attrTool, attrScope, attrIdleSince, attrLease, attrIncomplete, attrLastActive)
		vals[":active"] = s(string(StateActive))
		vals[":now"] = s(formatTime(now))
		upd = "SET #state = :active, #tool = :tool, #scope = :scope, #lastActivityAt = :now" + stamp(StateActive, false, nm, vals) +
			" REMOVE #idleSince, #lease, #incomplete"
	} else {
		if exists && it.Lease != nil && !c.leaseStale(it.Lease, now) {
			return nil, false, nil // a teardown is in progress
		}
		if exists && it.State == StateIdle && !it.IdleSince.IsZero() && it.Lease == nil {
			return nil, false, nil // already idle; keep the first idleSince
		}
		if exists && liveMark(it, now, c.o.MarkBound) {
			// A creator is running (one the backstop cannot see): record
			// nothing. A mark older than MarkBound is a creator that died,
			// and is removed with the rest.
			return nil, false, nil
		}
		nm = names(attrState, attrIdleSince, attrTool, attrScope, attrLease, attrEpoch, attrHolds, attrHeartbeat, attrMarks)
		vals[":idle"] = s(string(StateIdle))
		vals[":now"] = s(formatTime(now))
		vals[":stale"] = s(c.staleBefore(now))
		upd = "SET #state = :idle, #idleSince = if_not_exists(#idleSince, :now), #tool = :tool, #scope = :scope" +
			stamp(StateIdle, false, nm, vals)
		// As read: the epoch (an activation), and lastActivityAt (any other
		// change: a mark refreshed or ended, a hold removed, a release).
		cond = epochCond(it.Epoch, vals) + " AND " + laEqual(it.LastActivityAt, nm, vals) + " AND attribute_not_exists(#holds) AND " + noLiveLease +
			noLiveMarks(it, now, c.o.MarkBound, false, nm, vals)
		if at := endedAt(it, now); at.After(it.LastActivityAt) {
			vals[":ended"] = s(formatTime(at))
			upd += ", #lastActivityAt = :ended"
		}
		upd += " REMOVE #lease, #marks"
	}
	u := &types.Update{
		TableName:                 aws.String(TableName),
		Key:                       keyOf(key),
		UpdateExpression:          aws.String(upd),
		ExpressionAttributeNames:  nm,
		ExpressionAttributeValues: vals,
	}
	if cond != "" {
		u.ConditionExpression = aws.String(cond)
	}
	_, err = a.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: []types.TransactWriteItem{sentinelAbsent(), {Update: u}}})
	if err == nil {
		return nil, !exists, nil
	}
	b, err := classifyCancel(err)
	switch {
	case err != nil:
		return nil, false, err
	case b.what == "sentinel":
		return b, false, nil
	case b.what == "lease":
		// The item changed since it was read: a creator bumped the epoch,
		// a hold appeared, or a teardown claimed it. Whatever happened is
		// newer than this observation, so record nothing.
		return nil, false, nil
	default:
		return nil, false, errors.New("transaction conflict")
	}
}

// endedAt is when an idle write over it, as read, ends what keeps it in use
// that no time on it records, which the write records as its lastActivityAt
// (libs#96); zero when it ends nothing of the kind.
//
//   - Now, for a mark it removes: a creator this write takes for one that
//     died, by its own bound. A reader with a longer bound counted it live
//     until now; the mark's time plus this bound would move that reader's
//     IdleSince back.
//   - Now, for an older client's ACTIVE, which records no time (InUse: in
//     use until an idle write ends it).
//   - The stored idleSince, for an older client's IDLE or TEARDOWN, which
//     an older reader dated the item's idleness from: a teardown of one
//     whose holder died resumes at once, as its claimant judged it due.
//
// No reader's IdleSince moves back across the write: this version's take
// the stored idleSince anyway, and older ones read the stamp.
func endedAt(it Item, now time.Time) time.Time {
	switch {
	case len(it.Marks) > 0, untimed(it) && it.IdleSince.IsZero():
		return now
	case untimed(it):
		return it.IdleSince
	}
	return time.Time{}
}

// Claim takes the teardown lease on tool in scope, once the tool has been
// idle for at least grace. It sets state=TEARDOWN and a fresh lease, on
// condition that the item is still IDLE at the epoch and lastActivityAt it
// read, idleSince is at least grace old, no hold exists, no live lease
// exists, no MarkActive younger than Options.MarkBound is on it (InUse; with
// a grace of at least the bound, the idleSince condition refuses one
// anyway), and none of the creator marks it read (each older than
// Options.MarkBound, or it refuses) has been refreshed since. That last it
// checks mark by mark for up to 32 marks; past that, by the lastActivityAt
// every refresh stamps.
//
// The grace runs from the stored idleSince, which the first idle Observe
// (or SetIdleIfUnchanged) since the last activation sets: a scope can be
// claimed a grace after it was first recorded idle, however long before
// that its creators ended.
//
// After a successful Claim the caller must re-read its activity signals; if
// any is live it calls Lease.Release. Otherwise it deletes, calling
// Lease.Step before every delete, and Lease.Finish at the end.
//
// A refusal is a *NotClaimableError (errors.Is ErrNotClaimable).
func (c *Client) Claim(ctx context.Context, tool tags.Tool, scope string, grace time.Duration) (*Lease, error) {
	if grace < 0 {
		return nil, errors.New("lifecycle: negative grace")
	}
	a, _, key, err := c.target(tool, scope)
	if err != nil {
		return nil, err
	}
	refuse := func(why string) error { return &NotClaimableError{Tool: tool, Scope: scope, Reason: why} }
	it, exists, err := c.get(ctx, a, key)
	switch {
	case isNotFound(err):
		return nil, refuse("no lifecycle table")
	case err != nil:
		return nil, fmt.Errorf("lifecycle: read %s: %w", key, err)
	case !exists:
		return nil, refuse("no lifecycle item")
	}
	now := c.now()
	switch {
	case len(it.Holds) > 0:
		return nil, refuse(fmt.Sprintf("held by %v", it.Holds))
	case it.Lease != nil && !c.leaseStale(it.Lease, now):
		return nil, refuse("lease held by " + it.Lease.Owner)
	case liveMark(it, now, c.o.MarkBound):
		// A creator still running (a mark an older backstop's idle Observe
		// left); the write checks the marks read again (noLiveMarks).
		return nil, refuse("a creator's mark is live")
	case it.State != StateIdle || it.IdleSince.IsZero():
		return nil, refuse("state is " + string(it.State))
	case it.IdleFor(now) < grace:
		return nil, refuse(fmt.Sprintf("idle for %s of %s", it.IdleFor(now).Round(time.Second), grace))
	case !it.PulseAt.IsZero() && now.Sub(it.PulseAt) < c.o.MarkBound:
		// In use (InUse), as ClaimIfUnchanged and SetIdleIfUnchanged refuse
		// it. A grace of at least the bound refuses it anyway (an idle
		// Observe after a MarkActive sets idleSince no earlier); a shorter
		// one would not.
		return nil, refuse("a creator marked it active within the mark bound")
	}
	token, err := c.newToken()
	if err != nil {
		return nil, err
	}
	id, err := c.clientID()
	if err != nil {
		return nil, err
	}
	vals := map[string]types.AttributeValue{
		":teardown": s(string(StateTeardown)),
		":idle":     s(string(StateIdle)),
		":cutoff":   s(formatTime(now.Add(-grace))),
		":stale":    s(c.staleBefore(now)),
		":lease": &types.AttributeValueMemberM{Value: map[string]types.AttributeValue{
			attrToken:     s(token),
			attrOwner:     s(c.o.Owner),
			attrClient:    s(id),
			attrHeartbeat: s(formatTime(now)),
			attrStep:      s(""),
		}},
	}
	nm := names(attrState, attrLease, attrEpoch, attrIdleSince, attrHolds, attrHeartbeat, attrIncomplete)
	cond := "#state = :idle AND " + epochCond(it.Epoch, vals) + " AND " + laEqual(it.LastActivityAt, nm, vals) +
		" AND #idleSince <= :cutoff AND attribute_not_exists(#holds) AND " + noLiveLease + noLiveMarks(it, now, c.o.MarkBound, true, nm, vals)
	_, err = a.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName:                 aws.String(TableName),
		Key:                       keyOf(key),
		UpdateExpression:          aws.String("SET #state = :teardown, #lease = :lease" + stamp(StateTeardown, false, nm, vals) + " REMOVE #incomplete"),
		ConditionExpression:       aws.String(cond),
		ExpressionAttributeNames:  nm,
		ExpressionAttributeValues: vals,
	})
	switch {
	case isCCF(err):
		return nil, &NotClaimableError{Tool: tool, Scope: scope, Reason: "changed while claiming", Sent: true}
	case isNotFound(err):
		return nil, refuse("no lifecycle table")
	case err != nil:
		return nil, fmt.Errorf("lifecycle: claim %s: %w", key, err)
	}
	return &Lease{c: c, a: a, key: key, tool: tool, scope: scope, token: token}, nil
}

// Lease is a teardown claim on one tool and scope. Its token fences every
// write: once anyone else has changed the lease, every method returns an
// error wrapping ErrLeaseLost. It is safe for concurrent use.
type Lease struct {
	c     *Client
	a     API
	key   string
	tool  tags.Tool
	scope string
	token string
	// lock: taken by LockIfUnchanged (Unlock gives it back); otherwise a
	// teardown claim.
	lock bool

	mu   sync.Mutex
	done bool
}

// Token is the lease's fencing token.
func (l *Lease) Token() string { return l.token }

// Tool is the tool the lease is on.
func (l *Lease) Tool() tags.Tool { return l.tool }

// Scope is the scope the lease is on.
func (l *Lease) Scope() string { return l.scope }

// Step records that the holder is about to perform the delete step name, and
// refreshes the heartbeat. Call it before every delete; on error, delete
// nothing more.
func (l *Lease) Step(ctx context.Context, name string) error {
	now := l.c.now()
	return l.write(ctx, "step "+name, func(cond string, nm map[string]string, vals map[string]types.AttributeValue) error {
		nm["#heartbeat"], nm["#step"] = attrHeartbeat, attrStep
		vals[":now"], vals[":step"] = s(formatTime(now)), s(name)
		_, err := l.a.UpdateItem(ctx, &dynamodb.UpdateItemInput{
			TableName:                 aws.String(TableName),
			Key:                       keyOf(l.key),
			UpdateExpression:          aws.String("SET #lease.#heartbeat = :now, #lease.#step = :step"),
			ConditionExpression:       aws.String(cond),
			ExpressionAttributeNames:  nm,
			ExpressionAttributeValues: vals,
		})
		return err
	}, false)
}

// Release gives the lease up because activity was found: the item goes back
// to ACTIVE and idleSince is removed, so the grace period starts over.
//
// A lock's lease (LockIfUnchanged) it refuses with ErrNotALock: give a lock
// back with Unlock.
func (l *Lease) Release(ctx context.Context) error {
	if l.lock {
		return fmt.Errorf("lifecycle: release %s: %w", l.key, ErrNotALock)
	}
	return l.write(ctx, "release", func(cond string, nm map[string]string, vals map[string]types.AttributeValue) error {
		nm["#state"], nm["#idleSince"], nm["#incomplete"], nm["#lastActivityAt"] = attrState, attrIdleSince, attrIncomplete, attrLastActive
		vals[":active"], vals[":now"] = s(string(StateActive)), s(formatTime(l.c.now()))
		_, err := l.a.UpdateItem(ctx, &dynamodb.UpdateItemInput{
			TableName: aws.String(TableName),
			Key:       keyOf(l.key),
			UpdateExpression: aws.String("SET #state = :active, #lastActivityAt = :now" + stamp(StateActive, false, nm, vals) +
				" REMOVE #lease, #idleSince, #incomplete"),
			ConditionExpression:       aws.String(cond),
			ExpressionAttributeNames:  nm,
			ExpressionAttributeValues: vals,
		})
		return err
	}, true)
}

// Finish deletes the tool item once teardown is complete. Call
// CloseTableIfEmpty after it.
//
// A lock's lease (LockIfUnchanged) it refuses with ErrNotALock: a lock never
// deletes the item; give it back with Unlock.
func (l *Lease) Finish(ctx context.Context) error {
	if l.lock {
		return fmt.Errorf("lifecycle: finish %s: %w", l.key, ErrNotALock)
	}
	return l.write(ctx, "finish", func(cond string, nm map[string]string, vals map[string]types.AttributeValue) error {
		_, err := l.a.DeleteItem(ctx, &dynamodb.DeleteItemInput{
			TableName:                 aws.String(TableName),
			Key:                       keyOf(l.key),
			ConditionExpression:       aws.String(cond),
			ExpressionAttributeNames:  nm,
			ExpressionAttributeValues: vals,
		})
		return err
	}, true)
}

// write runs one token-fenced write. final marks the lease done on success.
func (l *Lease) write(ctx context.Context, what string, do func(cond string, nm map[string]string, vals map[string]types.AttributeValue) error, final bool) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.done {
		return fmt.Errorf("lifecycle: %s %s: lease already released or finished: %w", what, l.key, ErrLeaseLost)
	}
	err := do("#lease.#token = :token", names(attrLease, attrToken), map[string]types.AttributeValue{":token": s(l.token)})
	switch {
	case err == nil:
		if final {
			l.done = true
		}
		return nil
	case isCCF(err), isNotFound(err):
		l.done = true
		return fmt.Errorf("lifecycle: %s %s: %w", what, l.key, ErrLeaseLost)
	default:
		return fmt.Errorf("lifecycle: %s %s: %w", what, l.key, err)
	}
}
