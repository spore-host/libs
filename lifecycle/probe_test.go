package lifecycle_test

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/smithy-go"

	"github.com/spore-host/libs/lifecycle"
	"github.com/spore-host/libs/lifecycle/lifecycletest"
	"github.com/spore-host/libs/permission"
)

// snapshot is every item of the lifecycle table in f, by key.
func snapshot(f *lifecycletest.Fake) map[string]map[string]types.AttributeValue {
	out := map[string]map[string]types.AttributeValue{}
	for _, k := range f.Keys(lifecycle.TableName) {
		out[k] = f.Item(lifecycle.TableName, k)
	}
	return out
}

// TestProbeTeardownWritesNothing (libs#79): each probe is authorized by the
// fake (no IAM) and refused on its impossible condition, so the item, the
// sentinel and the table are exactly as they were, and the answer is nil.
func TestProbeTeardownWritesNothing(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	if err := e.c.MarkActive(ctx, tool, region); err != nil {
		t.Fatal(err)
	}
	f := e.fakes[region]
	before := snapshot(f)
	if err := e.c.ProbeTeardown(ctx, tool, region); err != nil {
		t.Fatalf("ProbeTeardown = %v, want nil", err)
	}
	for _, op := range []string{"TransactWriteItems", "UpdateItem", "DeleteItem"} {
		if f.Calls(op) == 0 {
			t.Errorf("no %s probe", op)
		}
	}
	if got := snapshot(f); !reflect.DeepEqual(got, before) {
		t.Errorf("the probe changed the table:\n before %v\n after  %v", before, got)
	}
	// An absent item stays absent: the probe never creates one.
	if err := e.c.ProbeTeardown(ctx, tool, "us-west-2"); err != nil {
		t.Fatal(err)
	}
	if err := e.c.ProbeTeardown(ctx, "spawn", region); err != nil {
		t.Fatal(err)
	}
	if got := snapshot(f); !reflect.DeepEqual(got, before) {
		t.Errorf("a probe of an absent item made one: %v", got)
	}
}

func TestProbeCloseWritesNothing(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	if err := e.c.MarkActive(ctx, tool, region); err != nil {
		t.Fatal(err)
	}
	f := e.fakes[region]
	var tableNames []string
	f.Err = func(op string, in any) error {
		if d, ok := in.(*dynamodb.DeleteTableInput); ok {
			tableNames = append(tableNames, aws.ToString(d.TableName))
		}
		return nil
	}
	before := snapshot(f)
	if err := e.c.ProbeClose(ctx, region); err != nil {
		t.Fatalf("ProbeClose = %v, want nil", err)
	}
	if got := snapshot(f); !reflect.DeepEqual(got, before) {
		t.Errorf("the probe changed the table:\n before %v\n after  %v", before, got)
	}
	if f.Status(lifecycle.TableName) == "" || len(f.Deletions()) != 0 {
		t.Fatal("the probe deleted the table")
	}
	if len(tableNames) != 1 || tableNames[0] == lifecycle.TableName || !permission.IsProbeName(tableNames[0]) ||
		!strings.HasPrefix(tableNames[0], lifecycle.TableName+"-probe-") {
		t.Errorf("DeleteTable probe names %v, want one probe name", tableNames)
	}
}

func apiErr(code string) error { return &smithy.GenericAPIError{Code: code, Message: code} }

// TestProbeAnswers: a refusal by IAM is permission.ErrDenied; anything else
// that is not the probe's own expected refusal is "cannot tell", never nil.
func TestProbeAnswers(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name   string
		op     string
		err    error
		denied bool
	}{
		{"the idle record denied", "TransactWriteItems", apiErr("AccessDeniedException"), true},
		{"the claim denied", "UpdateItem", apiErr("AccessDeniedException"), true},
		{"Finish denied", "DeleteItem", apiErr("AccessDeniedException"), true},
		{"throttled", "UpdateItem", apiErr("ThrottlingException"), false},
		{"network", "DeleteItem", errors.New("connection reset"), false},
		{"a not-found the probe did not name", "UpdateItem", apiErr("NoSuchBucket"), false},
		{"a transaction cancelled by a conflict", "TransactWriteItems", &types.TransactionCanceledException{
			CancellationReasons: []types.CancellationReason{{Code: aws.String("ConditionalCheckFailed")}, {Code: aws.String("TransactionConflict")}}}, false},
		{"a transaction cancelled with no failed condition", "TransactWriteItems", &types.TransactionCanceledException{
			CancellationReasons: []types.CancellationReason{{Code: aws.String("None")}, {Code: aws.String("None")}}}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t)
			if err := e.c.MarkActive(ctx, tool, region); err != nil {
				t.Fatal(err)
			}
			e.fakes[region].Err = func(op string, _ any) error {
				if op == c.op {
					return c.err
				}
				return nil
			}
			err := e.c.ProbeTeardown(ctx, tool, region)
			if err == nil || permission.Denied(err) != c.denied {
				t.Errorf("ProbeTeardown = %v, want denied %v", err, c.denied)
			}
		})
	}
	for _, op := range []string{"PutItem", "DeleteItem", "DeleteTable"} {
		t.Run("close: "+op+" denied", func(t *testing.T) {
			e := newEnv(t)
			if err := e.c.MarkActive(ctx, tool, region); err != nil {
				t.Fatal(err)
			}
			e.fakes[region].Err = func(o string, _ any) error {
				if o == op {
					return apiErr("AccessDeniedException")
				}
				return nil
			}
			if err := e.c.ProbeClose(ctx, region); !permission.Denied(err) {
				t.Errorf("ProbeClose = %v, want denied", err)
			}
		})
	}
}

// TestProbeAnswerCodes (libs#79 review): each probe counts only its own
// answer as allowed: a transaction whose every reason is a failed condition
// or none, a conditional write's ConditionalCheckFailedException, and
// DeleteTable's ResourceNotFoundException. The same codes on another probe
// cannot be told.
func TestProbeAnswerCodes(t *testing.T) {
	ctx := context.Background()
	reasons := func(codes ...string) error {
		var rs []types.CancellationReason
		for _, c := range codes {
			rs = append(rs, types.CancellationReason{Code: aws.String(c)})
		}
		return &types.TransactionCanceledException{CancellationReasons: rs}
	}
	ccf := &types.ConditionalCheckFailedException{Message: aws.String("ccf")}
	notFound := &types.ResourceNotFoundException{Message: aws.String("no table")}
	for _, c := range []struct {
		name  string
		op    string
		err   error
		close bool
		ok    bool
	}{
		{"both conditions failed", "TransactWriteItems", reasons("ConditionalCheckFailed", "ConditionalCheckFailed"), false, true},
		{"one failed, one not reached", "TransactWriteItems", reasons("None", "ConditionalCheckFailed"), false, true},
		{"one failed, one with no code", "TransactWriteItems", reasons("ConditionalCheckFailed", ""), false, true},
		{"a transaction answered a single write's code", "TransactWriteItems", ccf, false, false},
		{"a transaction cancelled for a validation error", "TransactWriteItems", reasons("ConditionalCheckFailed", "ValidationError"), false, false},
		{"the claim's UpdateItem answered a cancellation", "UpdateItem", reasons("ConditionalCheckFailed"), false, false},
		{"DeleteTable answered a failed condition", "DeleteTable", ccf, true, false},
		{"DeleteTable answered not-found", "DeleteTable", notFound, true, true},
		{"the sentinel's PutItem answered a cancellation", "PutItem", reasons("ConditionalCheckFailed"), true, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t)
			if err := e.c.MarkActive(ctx, tool, region); err != nil {
				t.Fatal(err)
			}
			e.fakes[region].Err = func(op string, _ any) error {
				if op == c.op {
					return c.err
				}
				return nil
			}
			var err error
			if c.close {
				err = e.c.ProbeClose(ctx, region)
			} else {
				err = e.c.ProbeTeardown(ctx, tool, region)
			}
			if (err == nil) != c.ok || permission.Denied(err) {
				t.Errorf("probe = %v, want allowed %v (and never denied)", err, c.ok)
			}
		})
	}
}

// TestProbeWithNoTable: a teardown there would have to make the table, which
// no probe can check: cannot tell, and no table is made.
func TestProbeWithNoTable(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	err := e.c.ProbeTeardown(ctx, tool, region)
	if err == nil || permission.Denied(err) || !errors.Is(err, lifecycle.ErrNoTable) || !strings.Contains(err.Error(), "no "+lifecycle.TableName+" table") {
		t.Errorf("ProbeTeardown with no table = %v", err)
	}
	if err := e.c.ProbeClose(ctx, region); err == nil || permission.Denied(err) || !errors.Is(err, lifecycle.ErrNoTable) {
		t.Errorf("ProbeClose with no table = %v", err)
	}
	if n := e.fakes[region].Calls("CreateTable"); n != 0 {
		t.Errorf("a probe made the table (%d CreateTable)", n)
	}
	if err := e.c.ProbeTeardown(ctx, tool, lifecycle.ScopeGlobal); err == nil {
		t.Error("ProbeTeardown of the global scope with no control table = nil")
	}
}

// TestProbeNowhere: a scope or region the client cannot reach is no answer.
func TestProbeNowhere(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, func(o *lifecycle.Options) {
		o.ControlRegion = ""
		o.DynamoDB = func(r string) (lifecycle.API, error) {
			if r != region {
				return nil, errors.New("no client for " + r)
			}
			return lifecycletest.New(), nil
		}
	})
	if err := e.c.ProbeTeardown(ctx, tool, lifecycle.ScopeGlobal); err == nil || permission.Denied(err) {
		t.Errorf("the global scope with no ControlRegion: %v", err)
	}
	if err := e.c.ProbeClose(ctx, "eu-west-1"); err == nil || !strings.Contains(err.Error(), "no client for eu-west-1") {
		t.Errorf("a region with no client: %v", err)
	}
}
