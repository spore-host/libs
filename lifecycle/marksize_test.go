package lifecycle_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"github.com/spore-host/libs/lifecycle"
	"github.com/spore-host/libs/lifecycle/lifecycletest"
)

// The writes that check the creator marks they judged (libs#96) carry one
// clause per mark, and an item holds any number of marks. A condition past
// DynamoDB's 4 KB is a ValidationException, not a refusal, and the idle
// Observe is the write that removes dead marks: unbounded, an item with a
// few hundred dead marks would never go idle. The fake enforces the limit,
// so these fail if the bound goes.

// written is one item write's expressions, as a writer sent them.
type written struct{ cond, upd string }

// record makes the fake keep every item write's expressions.
func (e *env) record() *[]written {
	var w []written
	e.fake().Err = func(op string, in any) error {
		switch in := in.(type) {
		case *dynamodb.UpdateItemInput:
			w = append(w, written{aws.ToString(in.ConditionExpression), aws.ToString(in.UpdateExpression)})
		case *dynamodb.TransactWriteItemsInput:
			for _, ti := range in.TransactItems {
				if u := ti.Update; u != nil {
					w = append(w, written{aws.ToString(u.ConditionExpression), aws.ToString(u.UpdateExpression)})
				}
			}
		}
		return nil
	}
	return &w
}

// putMarked writes the region's item as this package leaves it, in state,
// with n creator marks from at (tokens as Mark makes them) and the given
// lastActivityAt and idleSince (none when zero).
func (e *env) putMarked(t *testing.T, state lifecycle.State, n int, at, la, idleSince time.Time) {
	t.Helper()
	if _, err := e.c.Mark(context.Background(), tool, region); err != nil { // the table
		t.Fatal(err)
	}
	raw := map[string]types.AttributeValue{
		"pk": sAttr(lifecycle.ItemKey(tool, region)), "state": sAttr(string(state)), "epoch": nAttr(3),
		"tool": sAttr(string(tool)), "scope": sAttr(region), "stampState": sAttr(string(state)), "stampEpoch": nAttr(3),
		"lastActivityAt": sAttr(ts(la)), "activeAt": sAttr(ts(at)),
	}
	if n > 0 {
		marks := map[string]types.AttributeValue{}
		for i := range n {
			marks[fmt.Sprintf("%032x", i)] = sAttr(ts(at))
		}
		raw["marks"] = &types.AttributeValueMemberM{Value: marks}
	}
	if !idleSince.IsZero() {
		raw["idleSince"] = sAttr(ts(idleSince))
	}
	if err := e.fake().PutRaw(lifecycle.TableName, raw); err != nil {
		t.Fatal(err)
	}
}

// TestMarkChecksAreBounded: each write that checks the marks it judged, over
// an item with 0, 1, the cap, the cap+1 and 1000 dead marks, goes through,
// with a condition and update under 4 KB together; it checks each mark up to
// the cap, and none past it (the epoch and lastActivityAt pins then stand).
func TestMarkChecksAreBounded(t *testing.T) {
	ctx := context.Background()
	paths := []struct {
		name  string
		state lifecycle.State
		write func(e *env, it lifecycle.Item) error
	}{
		{"idle Observe", lifecycle.StateActive, func(e *env, _ lifecycle.Item) error {
			it, _, err := e.c.Observe(ctx, tool, region, false)
			if err == nil && (it.State != lifecycle.StateIdle || len(it.Marks) != 0) {
				err = fmt.Errorf("left %s with %d marks", it.State, len(it.Marks))
			}
			return err
		}},
		{"SetIdleIfUnchanged", lifecycle.StateActive, func(e *env, it lifecycle.Item) error {
			_, err := e.c.SetIdleIfUnchanged(ctx, tool, region, lifecycle.ExpectOf(it, true))
			return err
		}},
		{"Claim", lifecycle.StateIdle, func(e *env, _ lifecycle.Item) error {
			_, err := e.c.Claim(ctx, tool, region, grace)
			return err
		}},
		{"ClaimIfUnchanged", lifecycle.StateIdle, func(e *env, it lifecycle.Item) error {
			_, err := e.c.ClaimIfUnchanged(ctx, tool, region, grace, lifecycle.ExpectOf(it, true))
			return err
		}},
	}
	for _, p := range paths {
		for _, n := range []int{0, 1, lifecycle.MarkClauseCap, lifecycle.MarkClauseCap + 1, 1000} {
			t.Run(fmt.Sprintf("%s, %d marks", p.name, n), func(t *testing.T) {
				e := newEnv(t)
				var idle time.Time
				if p.state == lifecycle.StateIdle {
					idle = t0
				}
				e.putMarked(t, p.state, n, t0, t0, idle)
				e.advance(grace + 2*lifecycle.DefaultMarkBound)
				it, _ := e.read(region)
				w := e.record()
				if err := p.write(e, it); err != nil {
					t.Fatal(err)
				}
				checked, most := 0, 0
				for _, x := range *w {
					size := len(x.cond) + len(x.upd)
					if size >= lifecycletest.MaxExpressionBytes {
						t.Errorf("condition and update of %d bytes", size)
					}
					most = max(most, size)
					checked += strings.Count(x.cond, "#marks.#mk")
				}
				t.Logf("largest condition and update: %d bytes", most)
				want := n
				if n > lifecycle.MarkClauseCap {
					want = 0
				}
				if len(*w) == 0 || checked != want {
					t.Errorf("%d writes checked %d marks, want %d", len(*w), checked, want)
				}
			})
		}
	}
}

// TestThousandCreatorsCrash: a pipeline's thousand creators mark one scope
// and die. Once their marks age out, the scope goes idle and is claimed, by
// each route a backstop takes.
func TestThousandCreatorsCrash(t *testing.T) {
	ctx := context.Background()
	routes := []struct {
		name  string
		claim func(e *env) error
	}{
		{"Observe, then Claim", func(e *env) error {
			if _, _, err := e.c.Observe(ctx, tool, region, false); err != nil {
				return err
			}
			e.advance(grace)
			_, err := e.c.Claim(ctx, tool, region, grace)
			return err
		}},
		{"Observe, then judge and ClaimIfUnchanged", func(e *env) error {
			if _, _, err := e.c.Observe(ctx, tool, region, false); err != nil {
				return err
			}
			e.advance(grace)
			it, ok := e.read(region)
			if since := e.c.IdleSince(it, 0); e.c.InUse(it, 0) || e.clock().Sub(since) < grace {
				return fmt.Errorf("judged in use, or idle only since %v", since)
			}
			_, err := e.c.ClaimIfUnchanged(ctx, tool, region, 0, lifecycle.ExpectOf(it, ok))
			return err
		}},
		{"judge, SetIdleIfUnchanged, then ClaimIfUnchanged", func(e *env) error {
			it, ok := e.read(region)
			if e.c.InUse(it, 0) {
				return fmt.Errorf("dead marks judged in use")
			}
			if _, err := e.c.SetIdleIfUnchanged(ctx, tool, region, lifecycle.ExpectOf(it, ok)); err != nil {
				return err
			}
			e.advance(grace)
			it, ok = e.read(region)
			_, err := e.c.ClaimIfUnchanged(ctx, tool, region, 0, lifecycle.ExpectOf(it, ok))
			return err
		}},
	}
	for _, r := range routes {
		t.Run(r.name, func(t *testing.T) {
			e := newEnv(t)
			for range 1000 {
				if _, err := e.c.Mark(ctx, tool, region); err != nil {
					t.Fatal(err)
				}
			}
			if it, _ := e.read(region); len(it.Marks) != 1000 {
				t.Fatalf("%d marks", len(it.Marks))
			}
			e.advance(lifecycle.DefaultMarkBound + time.Minute)
			if err := r.claim(e); err != nil {
				t.Fatal(err)
			}
			if it, _ := e.read(region); it.State != lifecycle.StateTeardown || len(it.Marks) != 0 {
				t.Errorf("%s with %d marks, want TEARDOWN with none", it.State, len(it.Marks))
			}
		})
	}
}
