package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"github.com/spore-host/libs/tags"
)

// The residue marker (libs#118).
//
// A tool's residue is what outlives every scope's teardown: what its last
// mile removes under the global lease once no item of the tool is left
// (lastmile Options.Residue), such as the spawn-reaper-teardown schedule
// groups and the spawn-reaper-teardown-invoke role that the self-hosted
// reaper's removal of itself leaves behind. That lease lives in the control
// region's table, and a last mile never makes a table, so a caller that
// closes that table while the residue is left strands it for good. No
// closer can see another tool's residue, but every CloseTableIfEmpty, of
// any version, keeps a table that holds any item. So a tool that leaves
// residue records it in an item of its own there, the residue marker, and
// removes the marker once the residue is gone: while it is there, no closer
// closes the table.
//
// The marker's pk is "residue#<tool>" (ResidueKey), in the control region's
// table only. It is not a tool item: it has none of a tool item's
// attributes (no tool, scope, state, epoch, lease, holds, marks or times),
// so a reader of any version that lists the table reads it as an item of no
// tool, scope or state, not in use, held, leased, idle or incomplete:
// nothing to judge, claim or resume, only something that keeps the table.
// ListItems sets Item.ResidueOf on it. Its own attributes:
//
//	residueOf  the tool whose residue it records
//	since      RFC 3339: the first write since the marker was last cleared
//	markedAt   RFC 3339: the last write
//	token      random, new with every write: what a clear compares
//	owner      the last writer's Options.Owner
//	resources  string set: what the writers said they left (for people)
//
// Nothing that reads or writes a tool item touches it. A MarkActive, an
// Observe, a Claim or a Finish of the tool's global item leaves it as it is,
// so the marker outlives the global scope being active again: the residue
// is still in the account until it is removed.
//
// Every write of it checks the closing sentinel in the same transaction, as
// every write that can create an item does, so a marker never lands in a
// table that CloseTableIfEmpty has found empty. And no write of it makes the
// table: the marker belongs in the table that holds the tool's global lease,
// and a table that is gone has nothing left to keep.

// residuePrefix is the pk prefix of a residue marker.
const residuePrefix = "residue#"

// Attribute names of a residue marker (attrSince, attrToken and attrOwner
// too).
const (
	attrResidueOf = "residueOf"
	attrMarkedAt  = "markedAt"
	attrResources = "resources"
)

// ResidueKey returns the pk of tool's residue marker.
func ResidueKey(tool tags.Tool) string { return residuePrefix + string(tool) }

// residueOf is the tool whose residue marker pk is, or "" for any other key.
func residueOf(pk string) tags.Tool {
	if !strings.HasPrefix(pk, residuePrefix) {
		return ""
	}
	return tags.Tool(pk[len(residuePrefix):])
}

// Residue is a residue marker as read (GetResidue).
type Residue struct {
	Tool tags.Tool
	// Since is the first write since the marker was last cleared, and
	// MarkedAt the last write.
	Since, MarkedAt time.Time
	// Owner is the last writer's Options.Owner.
	Owner string
	// Token is new with every write: a clear removes the marker only while
	// it is still the one read (ClearResidueIfUnchanged, Lease.ClearResidue).
	Token string
	// Resources are what the writers said they left, sorted. They are for
	// people reading the table: what is left is the tool's to read again.
	Resources []string
}

func decodeResidue(m map[string]types.AttributeValue) Residue {
	r := Residue{
		Tool:     residueOf(str(m, attrPK)),
		Since:    parseTime(str(m, attrSince)),
		MarkedAt: parseTime(str(m, attrMarkedAt)),
		Owner:    str(m, attrOwner),
		Token:    str(m, attrToken),
	}
	if ss, ok := m[attrResources].(*types.AttributeValueMemberSS); ok {
		r.Resources = append([]string(nil), ss.Value...)
		sort.Strings(r.Resources)
	}
	return r
}

// residueTarget resolves tool's marker to the control region's client and
// the marker's key.
func (c *Client) residueTarget(tool tags.Tool) (API, string, string, error) {
	if err := validate(tool, ScopeGlobal); err != nil {
		return nil, "", "", err
	}
	region, err := c.RegionFor(ScopeGlobal)
	if err != nil {
		return nil, "", "", err
	}
	a, err := c.api(region)
	if err != nil {
		return nil, "", "", err
	}
	return a, region, ResidueKey(tool), nil
}

// GetResidue reads tool's residue marker in the control region, strongly
// consistent. It reports false when the marker, or the table, does not
// exist.
func (c *Client) GetResidue(ctx context.Context, tool tags.Tool) (Residue, bool, error) {
	a, _, key, err := c.residueTarget(tool)
	if err != nil {
		return Residue{}, false, err
	}
	out, err := a.GetItem(ctx, &dynamodb.GetItemInput{TableName: aws.String(TableName), Key: keyOf(key), ConsistentRead: aws.Bool(true)})
	switch {
	case isNotFound(err):
		return Residue{}, false, nil
	case err != nil:
		return Residue{}, false, fmt.Errorf("lifecycle: read %s: %w", key, err)
	case out == nil || out.Item == nil:
		return Residue{}, false, nil
	}
	return decodeResidue(out.Item), true, nil
}

// MarkResidue records that tool has left residue that its last mile removes
// under the global lease: it writes tool's residue marker in the control
// region's table (see the residue marker above), with resources (ARNs, or
// names; may be empty) added to the ones it lists. A marker already there
// keeps its Since and gets a new Token. It needs no lease: the marker only
// keeps the table. A tool that finishes its global lease as it leaves the
// residue writes it with Lease.FinishLeavingResidue instead, in the same
// transaction.
//
// It checks the closing sentinel in the same transaction. A stale sentinel
// (its closer died) it removes and writes again; a live closer's it waits
// for, one Options.PollInterval at a time, as it does for a throttle or a
// conflicting transaction, and gives up after four tries, with an error
// wrapping ErrTableClosing (or the last error). It never makes the table:
// with none, it returns an error wrapping ErrNoTable, and writes nothing.
func (c *Client) MarkResidue(ctx context.Context, tool tags.Tool, resources []string) error {
	return c.writeResidue(ctx, tool, resources, nil)
}

// FinishLeavingResidue is Finish, for a teardown of the global scope that
// leaves residue: in one transaction it deletes the tool's global item, on
// condition that the lease is still this one, and writes the tool's residue
// marker (MarkResidue), on condition that the table is not closing. So the
// table is kept from the moment the item goes: no closer finds it empty in
// between, and none finds it empty after.
//
// The residue is in the account whoever holds the lease, so a lease lost at
// the finish (a creator, or another caller, took it) still has the marker
// written, alone (MarkResidue), and returns an error wrapping ErrLeaseLost.
// A lease on another scope than the global one, or a lock's, is refused,
// and nothing is written. It retries and gives up as MarkResidue does; on
// any error but a lost lease, the lease is still held and the item there.
func (l *Lease) FinishLeavingResidue(ctx context.Context, resources []string) error {
	switch {
	case l.lock:
		return fmt.Errorf("lifecycle: finish %s: %w", l.key, ErrNotALock)
	case l.scope != ScopeGlobal:
		return fmt.Errorf("lifecycle: finish %s leaving residue: the residue marker is the global scope's, not %s's", l.key, l.scope)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.done {
		return fmt.Errorf("lifecycle: finish %s: lease already released or finished: %w", l.key, ErrLeaseLost)
	}
	err := l.c.writeResidue(ctx, l.tool, resources, l)
	if !errors.Is(err, ErrLeaseLost) {
		if err == nil {
			l.done = true
		}
		return err
	}
	l.done = true
	if merr := l.c.writeResidue(ctx, l.tool, resources, nil); merr != nil {
		return fmt.Errorf("%w; and the residue marker alone: %w", err, merr)
	}
	return fmt.Errorf("%w; the residue marker is written alone", err)
}

// residueWrite is the transaction item that writes tool's marker, keyed
// key, at now with token.
func (c *Client) residueWrite(key string, tool tags.Tool, resources []string, now time.Time, token string) types.TransactWriteItem {
	nm := names(attrResidueOf, attrSince, attrMarkedAt, attrToken, attrOwner)
	vals := map[string]types.AttributeValue{
		":tool": s(string(tool)), ":now": s(formatTime(now)), ":token": s(token), ":owner": s(c.o.Owner),
	}
	upd := "SET #residueOf = :tool, #since = if_not_exists(#since, :now), #markedAt = :now, #token = :token, #owner = :owner"
	if res := residueSet(resources); len(res) > 0 {
		nm["#resources"] = attrResources
		vals[":resources"] = &types.AttributeValueMemberSS{Value: res}
		upd += " ADD #resources :resources"
	}
	return types.TransactWriteItem{Update: &types.Update{
		TableName:                 aws.String(TableName),
		Key:                       keyOf(key),
		UpdateExpression:          aws.String(upd),
		ExpressionAttributeNames:  nm,
		ExpressionAttributeValues: vals,
	}}
}

// residueSet is resources as a string set: no empty strings, no repeats,
// sorted.
func residueSet(resources []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, r := range resources {
		if r = strings.TrimSpace(r); r != "" && !seen[r] {
			seen[r] = true
			out = append(out, r)
		}
	}
	sort.Strings(out)
	return out
}

// writeResidue writes tool's marker, and with lease, finishes it in the same
// transaction (lease's lock held by the caller).
func (c *Client) writeResidue(ctx context.Context, tool tags.Tool, resources []string, lease *Lease) error {
	a, region, key, err := c.residueTarget(tool)
	if err != nil {
		return err
	}
	what := "mark " + key
	if lease != nil {
		what = "finish " + lease.key + " leaving " + key
	}
	cleared := 0
	quick := false // the last try removed a dead closer's sentinel: the next goes at once
	var last error
	for attempt := 1; ; attempt++ {
		if attempt > 1 {
			if attempt > writeAttempts {
				return fmt.Errorf("lifecycle: %s: gave up after %d attempts: %w", what, writeAttempts, last)
			}
			if !quick {
				if err := c.again(ctx); err != nil {
					return err
				}
			}
		}
		quick = false
		token, err := c.newToken()
		if err != nil {
			return err
		}
		items := []types.TransactWriteItem{sentinelAbsent(), c.residueWrite(key, tool, resources, c.now(), token)}
		if lease != nil {
			items = append(items, types.TransactWriteItem{Delete: &types.Delete{
				TableName:                 aws.String(TableName),
				Key:                       keyOf(lease.key),
				ConditionExpression:       aws.String("#lease.#token = :token"),
				ExpressionAttributeNames:  names(attrLease, attrToken),
				ExpressionAttributeValues: map[string]types.AttributeValue{":token": s(lease.token)},
			}})
		}
		_, err = a.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: items})
		if err == nil {
			return nil
		}
		if isNotFound(err) {
			if lease != nil {
				return fmt.Errorf("lifecycle: %s: the table is gone: %w (%w)", what, ErrLeaseLost, ErrNoTable)
			}
			return fmt.Errorf("lifecycle: %s in %s: %w", what, region, ErrNoTable)
		}
		reasons, ok := cancellation(err)
		if !ok {
			if !retryable(err) {
				return fmt.Errorf("lifecycle: %s: %w", what, err)
			}
			last = err
			continue
		}
		if lease != nil {
			if _, lost := reasonCCF(reasons, 2); lost {
				return fmt.Errorf("lifecycle: %s: %w", what, ErrLeaseLost)
			}
		}
		item, closing := reasonCCF(reasons, 0)
		switch {
		case closing && c.sentinelStale(item, c.now()) && cleared < 2:
			// A closer that died left it: removed, and written again at once.
			cleared++
			clear, cerr := c.clearStaleSentinel(ctx, a, c.now())
			if cerr != nil && !retryable(cerr) {
				return fmt.Errorf("lifecycle: %s: %w", what, cerr)
			}
			quick = clear && cerr == nil
			last = ErrTableClosing
		case closing:
			// A live closer's: it finds an item, and drops it, or closes the
			// table, which the next try finds gone.
			last = ErrTableClosing
		default:
			last = errors.New("a conflicting transaction")
		}
	}
}

// residueUnchanged is the condition that tool's marker is still r: its
// token as read (or, for one read with none, still none). An absent marker
// fails it.
func residueUnchanged(r Residue) (string, map[string]string, map[string]types.AttributeValue) {
	if r.Token == "" {
		return "attribute_exists(#pk) AND attribute_not_exists(#token)", names(attrPK, attrToken), nil
	}
	return "#token = :xtoken", names(attrToken), map[string]types.AttributeValue{":xtoken": s(r.Token)}
}

// ClearResidueIfUnchanged removes r.Tool's residue marker if it is still r,
// as read (its Token): for a tool that removed its residue itself, outside
// a last mile (`spawn reaper teardown`), which reads the marker first,
// removes everything it stands for, and then clears it. A marker written
// again since (a removal of itself that left residue again) is left, with
// ErrChanged. A marker or a table already gone is nil. It needs no lease;
// one write, and no retry.
func (c *Client) ClearResidueIfUnchanged(ctx context.Context, r Residue) error {
	a, _, key, err := c.residueTarget(r.Tool)
	if err != nil {
		return err
	}
	cond, nm, vals := residueUnchanged(r)
	_, err = a.DeleteItem(ctx, &dynamodb.DeleteItemInput{
		TableName:                           aws.String(TableName),
		Key:                                 keyOf(key),
		ConditionExpression:                 aws.String(cond),
		ExpressionAttributeNames:            nm,
		ExpressionAttributeValues:           vals,
		ReturnValuesOnConditionCheckFailure: types.ReturnValuesOnConditionCheckFailureAllOld,
	})
	var cc *types.ConditionalCheckFailedException
	switch {
	case err == nil, isNotFound(err):
		return nil
	case errors.As(err, &cc) && len(cc.Item) == 0:
		return nil // gone already
	case errors.As(err, &cc):
		return fmt.Errorf("lifecycle: clear %s: %w", key, ErrChanged)
	}
	return fmt.Errorf("lifecycle: clear %s: %w", key, err)
}

// ClearResidue removes the lease's tool's residue marker under the lease,
// once its residue is gone: in one transaction, on condition that the lease
// is still this one and the marker still r, as read (its Token). A last mile
// that holds the global lease and has found every resource the marker stands
// for gone calls it before it finishes the lease. A lost lease is
// ErrLeaseLost; a marker written again since is ErrChanged, and left; a
// marker already gone is nil. Only a claim on the global scope of r.Tool may
// clear it. One write, and no retry.
func (l *Lease) ClearResidue(ctx context.Context, r Residue) error {
	switch {
	case l.lock:
		return fmt.Errorf("lifecycle: clear the residue marker under %s: %w", l.key, ErrNotALock)
	case l.scope != ScopeGlobal || r.Tool != l.tool:
		return fmt.Errorf("lifecycle: clear %s under %s: only the global lease of %s may", ResidueKey(r.Tool), l.key, r.Tool)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	key := ResidueKey(r.Tool)
	if l.done {
		return fmt.Errorf("lifecycle: clear %s: lease already released or finished: %w", key, ErrLeaseLost)
	}
	cond, nm, vals := residueUnchanged(r)
	_, err := l.a.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: []types.TransactWriteItem{
		{ConditionCheck: &types.ConditionCheck{
			TableName:                 aws.String(TableName),
			Key:                       keyOf(l.key),
			ConditionExpression:       aws.String("#lease.#token = :token"),
			ExpressionAttributeNames:  names(attrLease, attrToken),
			ExpressionAttributeValues: map[string]types.AttributeValue{":token": s(l.token)},
		}},
		{Delete: &types.Delete{
			TableName:                           aws.String(TableName),
			Key:                                 keyOf(key),
			ConditionExpression:                 aws.String(cond),
			ExpressionAttributeNames:            nm,
			ExpressionAttributeValues:           vals,
			ReturnValuesOnConditionCheckFailure: types.ReturnValuesOnConditionCheckFailureAllOld,
		}},
	}})
	if err == nil {
		return nil
	}
	if isNotFound(err) {
		l.done = true
		return fmt.Errorf("lifecycle: clear %s: the table is gone: %w", key, ErrLeaseLost)
	}
	reasons, ok := cancellation(err)
	if !ok {
		return fmt.Errorf("lifecycle: clear %s: %w", key, err)
	}
	if _, lost := reasonCCF(reasons, 0); lost {
		l.done = true
		return fmt.Errorf("lifecycle: clear %s: %w", key, ErrLeaseLost)
	}
	if item, changed := reasonCCF(reasons, 1); changed {
		if len(item) == 0 {
			return nil // gone already
		}
		return fmt.Errorf("lifecycle: clear %s: %w", key, ErrChanged)
	}
	return fmt.Errorf("lifecycle: clear %s: a conflicting transaction: %w", key, err)
}

// ProbeClearResidue checks, writing nothing, that this Client's credentials
// may make Lease.ClearResidue's write for tool (a TransactWriteItems with a
// ConditionCheck on the tool's global item and a DeleteItem of its residue
// marker), sent with conditions no item can meet. It returns as
// ProbeTeardown does: nil when DynamoDB authorized it, an error wrapping
// permission.ErrDenied when IAM refused it, and any other error (no table
// in the control region: ErrNoTable) when it cannot tell.
func (c *Client) ProbeClearResidue(ctx context.Context, tool tags.Tool) error {
	a, region, key, err := c.residueTarget(tool)
	if err != nil {
		return err
	}
	_, err = a.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: []types.TransactWriteItem{
		{ConditionCheck: &types.ConditionCheck{
			TableName: aws.String(TableName), Key: keyOf(ItemKey(tool, ScopeGlobal)),
			ConditionExpression: aws.String(impossibleCond), ExpressionAttributeNames: names(attrPK),
		}},
		{Delete: &types.Delete{
			TableName: aws.String(TableName), Key: keyOf(key),
			ConditionExpression: aws.String(impossibleCond), ExpressionAttributeNames: names(attrPK),
		}},
	}})
	return c.probe(region, key, "the residue marker's clear (TransactWriteItems)", transactAnswer(err))
}
