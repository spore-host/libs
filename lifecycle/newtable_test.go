package lifecycle_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"github.com/spore-host/libs/lifecycle"
)

// settlingTable makes region's fake refuse every write (TransactWriteItems,
// UpdateItem, PutItem) with a not-found the first n times after the table
// is created, as a table that has just turned ACTIVE did live (libs#103).
func settlingTable(e *env, n int) *int {
	var mu sync.Mutex
	made, refused := false, 0
	e.fakes[region].Err = func(op string, _ any) error {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case op == "CreateTable":
			made = true
		case (op == "TransactWriteItems" || op == "UpdateItem" || op == "PutItem") && made && refused < n:
			refused++
			return &types.ResourceNotFoundException{Message: aws.String("Requested resource not found")}
		}
		return nil
	}
	return &refused
}

// TestSetIdleWaitsForANewTable (libs#103): a teardown claiming a region with
// no table makes it, and the table then refuses the first writes. Three
// in a row made SetIdleIfUnchanged give up ("no table"), leaving the table
// it made (lagotto#377).
func TestSetIdleWaitsForANewTable(t *testing.T) {
	e := newEnv(t)
	refused := settlingTable(e, 4)
	if _, err := e.c.SetIdleIfUnchanged(context.Background(), tool, region, lifecycle.Expect{}); err != nil {
		t.Fatalf("SetIdleIfUnchanged on a table that settles: %v", err)
	}
	if *refused != 4 {
		t.Errorf("the write was refused %d times, want 4", *refused)
	}
	if it, ok := e.read(region); !ok || it.State != lifecycle.StateIdle {
		t.Errorf("item = %+v, %v; want IDLE", it, ok)
	}
	for _, d := range e.sleeps {
		if d != lifecycle.DefaultTablePollInterval {
			t.Errorf("waited %s between writes, want the table poll %s", d, lifecycle.DefaultTablePollInterval)
		}
	}
}

// TestObserveWaitsForANewTable: the poller's first Observe in a region makes
// the table, and must not fail on its first writes either.
func TestObserveWaitsForANewTable(t *testing.T) {
	e := newEnv(t)
	refused := settlingTable(e, 4)
	o, err := e.c.ObserveDetail(context.Background(), tool, region, false)
	if err != nil {
		t.Fatalf("ObserveDetail on a table that settles: %v", err)
	}
	if *refused != 4 {
		t.Errorf("the write was refused %d times, want 4", *refused)
	}
	if !o.MadeTable {
		t.Error("MadeTable is false; the call made the table")
	}
	if _, ok := e.read(region); !ok {
		t.Error("no item after the observation")
	}
}

// TestANewTableThatNeverSettlesTimesOut: the wait is bounded by WaitTimeout,
// and the error says not found and timed out.
func TestANewTableThatNeverSettlesTimesOut(t *testing.T) {
	for name, call := range map[string]func(e *env) error{
		"SetIdleIfUnchanged": func(e *env) error {
			_, err := e.c.SetIdleIfUnchanged(context.Background(), tool, region, lifecycle.Expect{})
			return err
		},
		"ObserveDetail": func(e *env) error {
			_, err := e.c.ObserveDetail(context.Background(), tool, region, false)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, func(o *lifecycle.Options) { o.WaitTimeout = time.Minute })
			settlingTable(e, 1<<30)
			err := call(e)
			var nf *types.ResourceNotFoundException
			if !errors.Is(err, lifecycle.ErrWaitTimeout) || !errors.As(err, &nf) {
				t.Fatalf("err = %v; want not-found and ErrWaitTimeout", err)
			}
			if errors.Is(err, lifecycle.ErrChanged) {
				t.Errorf("a table that never settles is not ErrChanged: %v", err)
			}
			var waited time.Duration
			for _, d := range e.sleeps {
				waited += d
			}
			if waited > time.Minute+lifecycle.DefaultTablePollInterval {
				t.Errorf("waited %s, past the 1m WaitTimeout", waited)
			}
		})
	}
}

// TestMarkActiveWaitsForANewTable: a creator that makes the table waits it
// out too (it treats a table that keeps refusing as a blocker).
func TestMarkActiveWaitsForANewTable(t *testing.T) {
	e := newEnv(t)
	refused := settlingTable(e, 6)
	if err := e.c.MarkActive(context.Background(), tool, region); err != nil {
		t.Fatalf("MarkActive on a table that settles: %v", err)
	}
	if *refused != 6 {
		t.Errorf("the write was refused %d times, want 6", *refused)
	}
	if it, ok := e.read(region); !ok || it.State != lifecycle.StateActive {
		t.Errorf("item = %+v, %v; want ACTIVE", it, ok)
	}
}
