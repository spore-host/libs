package permission_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/aws/smithy-go"

	"github.com/spore-host/libs/permission"
)

func apiErr(code string) error { return &smithy.GenericAPIError{Code: code, Message: "m"} }

func TestClassify(t *testing.T) {
	allowed := []string{"ConditionalCheckFailedException", "TransactionCanceledException", "DryRunOperation",
		"NoSuchEntity", "ResourceNotFoundException", "NoSuchBucket", "NotFound"}
	for _, code := range allowed {
		if err := permission.Classify(fmt.Errorf("op: %w", apiErr(code))); err != nil {
			t.Errorf("%s = %v, want allowed (nil)", code, err)
		}
	}
	denied := []string{"AccessDenied", "AccessDeniedException", "UnauthorizedOperation", "AuthorizationError"}
	for _, code := range denied {
		err := permission.Classify(apiErr(code))
		if !permission.Denied(err) || !errors.Is(err, permission.ErrDenied) {
			t.Errorf("%s = %v, want denied", code, err)
		}
	}
	// A refusal in the message only.
	if err := permission.Classify(errors.New("User: x is not authorized to perform: iam:DeleteRole")); !permission.Denied(err) {
		t.Errorf("message refusal = %v, want denied", err)
	}
	// Cannot tell: not nil, not denied.
	for _, err := range []error{apiErr("ThrottlingException"), apiErr("ValidationException"), apiErr("ExpiredToken"), errors.New("dial tcp: timeout")} {
		got := permission.Classify(err)
		if got == nil || permission.Denied(got) || !strings.Contains(got.Error(), "cannot tell") || !errors.Is(got, err) {
			t.Errorf("Classify(%v) = %v, want cannot tell, wrapping it", err, got)
		}
	}
	// A probe that succeeded proved nothing.
	if err := permission.Classify(nil); !errors.Is(err, permission.ErrNoAnswer) || permission.Denied(err) {
		t.Errorf("Classify(nil) = %v, want ErrNoAnswer", err)
	}
}

func TestProbeName(t *testing.T) {
	a, b := permission.ProbeName("lagotto-", 64), permission.ProbeName("lagotto-", 64)
	if a == b {
		t.Fatalf("two probe names are the same: %q", a)
	}
	for _, n := range []string{a, b} {
		if !strings.HasPrefix(n, "lagotto-probe-") || len(n) != len("lagotto-probe-")+32 || !permission.IsProbeName(n) {
			t.Errorf("ProbeName = %q", n)
		}
	}
	// The prefix is cut, never the random part.
	long := permission.ProbeName(strings.Repeat("x", 100), 40)
	if len(long) != 40 || !permission.IsProbeName(long) || !strings.HasPrefix(long, "xx") {
		t.Errorf("cut ProbeName = %q (%d)", long, len(long))
	}
	if n := permission.ProbeName("p-", 0); !permission.IsProbeName(n) {
		t.Errorf("no limit: %q", n)
	}
	func() {
		defer func() {
			if recover() == nil {
				t.Error("ProbeName with no room for its random part did not panic")
			}
		}()
		permission.ProbeName("x", 10)
	}()
	for _, n := range []string{"lagotto-capacity-poller-role", "x-probe-", "x-probe-zz" + strings.Repeat("0", 30), "probe-" + strings.Repeat("a", 31)} {
		if permission.IsProbeName(n) {
			t.Errorf("IsProbeName(%q) = true", n)
		}
	}
}
