package lifecycle

import (
	"context"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"github.com/spore-host/libs/permission"
	"github.com/spore-host/libs/tags"
)

// The finish checks (libs#79). A caller about to claim a teardown lease, or
// to write the closing sentinel, first checks that its own credentials can
// make every write that follows: a claim it cannot end keeps every creator
// waiting until it goes stale, and one it gives back as activity found
// (Release) restarts the grace. Each check sends the real write, on the real
// table and key, with a condition no item can meet (impossibleCond): DynamoDB
// authorizes it, with every IAM condition evaluated on the request as the
// real one would be (the action, the table, dynamodb:LeadingKeys), and then
// refuses it on its condition, writing nothing (package permission).

// impossibleCond is a condition no item meets, present or absent.
const impossibleCond = "attribute_exists(#pk) AND attribute_not_exists(#pk)"

// probeUpdate is an update naming every top-level attribute a teardown's
// UpdateItem writes (the claims, Step, Release, Suspend, the idle record), so
// that a grant limited by dynamodb:Attributes is judged on the same ones.
const probeUpdate = "SET #state = :v, #lease = :v, #idleSince = :v, #lastActivityAt = :v, #stampState = :v, #stampEpoch = :n, #tool = :v, #scope = :v REMOVE #incomplete, #marks"

func probeNames() map[string]string {
	return names(attrPK, attrState, attrLease, attrIdleSince, attrLastActive, attrStampState, attrStampEpoch, attrTool, attrScope, attrIncomplete, attrMarks)
}

func probeVals() map[string]types.AttributeValue {
	return map[string]types.AttributeValue{":v": s("probe"), ":n": n(0)}
}

// ProbeTeardown checks, writing nothing, that this Client's credentials may
// make every write a teardown of tool in scope makes on its item: the idle
// record (Observe, SetIdleIfUnchanged: a TransactWriteItems with a
// ConditionCheck on the closing sentinel), the claim and its Step,
// Release and Suspend (UpdateItem), and Finish (DeleteItem). Each is sent on
// the item's own key with a condition no item can meet (see package
// permission).
//
// It returns nil when DynamoDB authorized all three; an error wrapping
// permission.ErrDenied when IAM refused one; and any other error when it
// cannot tell: a throttle, a network error, or no table in the scope's
// region (a teardown there would have to create one, which no probe can
// check without creating it). A caller treats every error as "do not claim".
func (c *Client) ProbeTeardown(ctx context.Context, tool tags.Tool, scope string) error {
	a, region, key, err := c.target(tool, scope)
	if err != nil {
		return err
	}
	probes := []struct {
		what string
		call func() error
	}{
		{"the idle record (TransactWriteItems)", func() error {
			_, err := a.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: []types.TransactWriteItem{
				{ConditionCheck: &types.ConditionCheck{
					TableName: aws.String(TableName), Key: keyOf(SentinelKey),
					ConditionExpression: aws.String(impossibleCond), ExpressionAttributeNames: names(attrPK),
				}},
				{Update: &types.Update{
					TableName: aws.String(TableName), Key: keyOf(key),
					UpdateExpression: aws.String(probeUpdate), ConditionExpression: aws.String(impossibleCond),
					ExpressionAttributeNames: probeNames(), ExpressionAttributeValues: probeVals(),
				}},
			}})
			return err
		}},
		{"the claim, its heartbeat, Release and Suspend (UpdateItem)", func() error {
			_, err := a.UpdateItem(ctx, &dynamodb.UpdateItemInput{
				TableName: aws.String(TableName), Key: keyOf(key),
				UpdateExpression: aws.String(probeUpdate), ConditionExpression: aws.String(impossibleCond),
				ExpressionAttributeNames: probeNames(), ExpressionAttributeValues: probeVals(),
			})
			return err
		}},
		{"Finish (DeleteItem)", func() error {
			_, err := a.DeleteItem(ctx, &dynamodb.DeleteItemInput{
				TableName: aws.String(TableName), Key: keyOf(key),
				ConditionExpression: aws.String(impossibleCond), ExpressionAttributeNames: names(attrPK),
			})
			return err
		}},
	}
	for _, p := range probes {
		if err := c.probe(region, key, p.what, p.call()); err != nil {
			return err
		}
	}
	return nil
}

// ProbeClose checks, writing nothing, that this Client's credentials may
// make every write CloseTableIfEmpty makes in region: the closing sentinel
// (PutItem), its removal (DeleteItem), each on the sentinel's own key with a
// condition no item can meet, and DeleteTable, sent for a table that cannot
// exist (permission.ProbeName): a grant scoped to the lifecycle table's exact
// name does not cover that, and reads as refused. Its reads (the scan, the
// sentinel's re-read) are the ones the caller made to find the table empty.
//
// It returns as ProbeTeardown does. No table in region is "cannot tell":
// there is nothing to close.
func (c *Client) ProbeClose(ctx context.Context, region string) error {
	a, err := c.api(region)
	if err != nil {
		return err
	}
	_, err = a.PutItem(ctx, &dynamodb.PutItemInput{
		TableName:                aws.String(TableName),
		Item:                     map[string]types.AttributeValue{attrPK: s(SentinelKey), attrToken: s("probe"), attrOwner: s(c.o.Owner), attrSince: s("probe")},
		ConditionExpression:      aws.String(impossibleCond),
		ExpressionAttributeNames: names(attrPK),
	})
	if err := c.probe(region, SentinelKey, "the closing sentinel (PutItem)", err); err != nil {
		return err
	}
	_, err = a.DeleteItem(ctx, &dynamodb.DeleteItemInput{
		TableName: aws.String(TableName), Key: keyOf(SentinelKey),
		ConditionExpression: aws.String(impossibleCond), ExpressionAttributeNames: names(attrPK),
	})
	if err := c.probe(region, SentinelKey, "the closing sentinel's removal (DeleteItem)", err); err != nil {
		return err
	}
	name := permission.ProbeName(TableName+"-", 255)
	if name == TableName || !permission.IsProbeName(name) {
		return fmt.Errorf("lifecycle: probe DeleteTable in %s: bad probe name %q", region, name)
	}
	_, err = a.DeleteTable(ctx, &dynamodb.DeleteTableInput{TableName: aws.String(name)})
	if err := permission.Classify(err); err != nil {
		return fmt.Errorf("lifecycle: probe DeleteTable in %s: %w", region, err)
	}
	return nil
}

// probe classifies one conditional write's answer. A write on a real key
// that found no table is not an answer: the table would have to be made.
func (c *Client) probe(region, key, what string, err error) error {
	if isNotFound(err) {
		return fmt.Errorf("lifecycle: probe %s on %s in %s: cannot tell: no %s table there", what, key, region, TableName)
	}
	if err := permission.Classify(err); err != nil {
		return fmt.Errorf("lifecycle: probe %s on %s in %s: %w", what, key, region, err)
	}
	return nil
}
