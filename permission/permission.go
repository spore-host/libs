// Package permission answers one question without changing anything: may the
// caller's own credentials make a given AWS call? It is the "can it finish?"
// half of leave-no-trace's reap mode (spore-host/spore-host#752, libs#79): a
// CLI's last mile must not take a teardown lease it cannot carry to the end,
// because a lease left live keeps every creator waiting until it goes stale
// (20 min), and one given back as "activity found" restarts the grace.
//
// # The probe
//
// A probe is the real API call, sent so that it cannot change anything once
// IAM has let it through. AWS authorizes a request before it reads the
// resource the request names, so the error tells the two apart:
//
//   - DynamoDB: the write, on the real table and the real key, with a
//     condition no item can meet. Authorized, it fails its condition
//     (ConditionalCheckFailedException, or TransactionCanceledException for
//     a transaction) and writes nothing. This is exact: the same action, the
//     same table ARN, the same dynamodb:LeadingKeys.
//   - EC2: the call with DryRun set (DryRunOperation when allowed).
//   - Everything else (IAM, Lambda, EventBridge Scheduler, S3, DynamoDB
//     DeleteTable, ...): the delete of a name that cannot exist
//     (ProbeName: the resource's own prefix plus a fresh 128-bit random
//     suffix). Authorized, it answers not-found.
//
// Classify reads the answer: allowed (nil), refused (an error wrapping
// ErrDenied), or anything else, which means "cannot tell". A caller treats
// cannot tell as refused: it does not claim.
//
// # What a probe can get wrong
//
// IAM is evaluated on the probe's own request. For the DynamoDB and DryRun
// probes that is the real request; for a probe by a name that cannot exist it
// is a sibling name, so:
//
//   - A grant scoped to exact names (role/lagotto-instance-role) does not
//     cover the probe's name: it reads as refused. Safe: the caller does not
//     claim.
//   - A grant conditioned on the resource's tags (aws:ResourceTag/...) has no
//     tags to match on a resource that does not exist: an Allow reads as
//     refused (safe); a Deny matching a tag value reads as allowed (unsafe:
//     the real delete is then refused). So is a Deny on the real resource's
//     exact ARN under a broader Allow.
//
// The unsafe cases make a claim that then fails its delete. That is bounded
// by the caller, not by the probe: the last mile gives the lease back
// (Suspend, keeping the grace) within its own budget, before the process
// exits. A probe never decides that something may be deleted: the delete
// guard (footprint.Deletable) and the live re-check still do.
//
// Probes are cheap (one call each, made only when a teardown would be
// claimed), and their only trace is the failed call itself in CloudTrail (and
// a failed conditional write's consumed write capacity).
package permission

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/aws/smithy-go"
)

// ErrDenied is what Classify wraps when IAM refused the probe: the caller may
// not make that call.
var ErrDenied = errors.New("not permitted")

// ErrNoAnswer is what Classify wraps when a probe that cannot succeed did:
// the call returned no error at all, so it proved nothing (see Classify).
var ErrNoAnswer = errors.New("the probe returned no error, so it proved nothing")

// deniedCodes are the error codes AWS services use for an IAM refusal.
var deniedCodes = map[string]bool{
	"AccessDenied":                true,
	"AccessDeniedException":       true,
	"UnauthorizedOperation":       true,
	"UnauthorizedAccess":          true,
	"AuthorizationError":          true,
	"AuthorizationErrorException": true,
	"Forbidden":                   true,
	"ForbiddenException":          true,
}

// allowedCodes are the answers a probe gets once IAM has let it through: the
// condition it was built to fail, the dry run, or the absence of the name it
// was built to miss.
var allowedCodes = map[string]bool{
	// DynamoDB: the impossible condition.
	"ConditionalCheckFailedException": true,
	"TransactionCanceledException":    true,
	// EC2: DryRun.
	"DryRunOperation": true,
	// Not found, by service.
	"NoSuchEntity":              true, // IAM
	"ResourceNotFoundException": true, // DynamoDB, Lambda, Scheduler, Logs, ...
	"NotFoundException":         true,
	"NoSuchBucket":              true, // S3
	"NoSuchKey":                 true,
	"NotFound":                  true, // SNS
	"AWS.SimpleQueueService.NonExistentQueue": true, // SQS
	"QueueDoesNotExist":                       true,
}

// Classify reads the answer to a probe: nil when IAM allowed the call (the
// impossible condition failed, the dry run answered, or the name was not
// found), an error wrapping ErrDenied (and err) when IAM refused it, and any
// other error, wrapping err, when it cannot tell (a throttle, a network
// error, expired credentials, a validation error, a table that does not
// exist for a write on a real key...).
//
// A nil err is ErrNoAnswer: a probe is built so that it cannot succeed, so
// one that did proved nothing (and, for a probe by a name that cannot exist,
// means the name existed after all).
func Classify(err error) error {
	if err == nil {
		return ErrNoAnswer
	}
	var ae smithy.APIError
	if errors.As(err, &ae) {
		code := ae.ErrorCode()
		switch {
		case deniedCodes[code]:
			return fmt.Errorf("%w: %w", ErrDenied, err)
		case allowedCodes[code]:
			return nil
		}
	}
	// Some services answer a refusal only in the message.
	if msg := err.Error(); strings.Contains(msg, "not authorized to perform") || strings.Contains(msg, "AccessDenied") {
		return fmt.Errorf("%w: %w", ErrDenied, err)
	}
	return fmt.Errorf("cannot tell: %w", err)
}

// Denied reports whether err is a refusal by IAM (it wraps ErrDenied).
func Denied(err error) bool { return errors.Is(err, ErrDenied) }

// probeSuffixLen is the length of ProbeName's random suffix: 128 bits, hex.
const probeSuffixLen = 32

// ProbeName returns a resource name that cannot exist, for a probe by a name
// that cannot exist: prefix, "probe-", and 128 random bits in hex, cut to max
// bytes (0 for no limit) by shortening the prefix, never the random part. A
// prefix in the tool's own namespace ("lagotto-") keeps a grant scoped to it
// (role/lagotto-*) covering the probe. It panics if max leaves no room for
// the random part, or if the system's random source fails: a probe name
// without its random part could name a real resource.
func ProbeName(prefix string, max int) string {
	b := make([]byte, probeSuffixLen/2)
	if _, err := rand.Read(b); err != nil {
		panic(fmt.Sprintf("permission: random source: %v", err))
	}
	suffix := "probe-" + hex.EncodeToString(b)
	if max > 0 {
		if max < len(suffix) {
			panic(fmt.Sprintf("permission: a probe name needs %d bytes, max is %d", len(suffix), max))
		}
		if len(prefix)+len(suffix) > max {
			prefix = prefix[:max-len(suffix)]
		}
	}
	return prefix + suffix
}

// IsProbeName reports whether name is one ProbeName made: it ends in
// "probe-" and 32 hex digits. A prober checks it before a delete by name,
// so that a bug can never send the real resource's name.
func IsProbeName(name string) bool {
	i := strings.LastIndex(name, "probe-")
	if i < 0 || len(name)-i-len("probe-") != probeSuffixLen {
		return false
	}
	_, err := hex.DecodeString(name[i+len("probe-"):])
	return err == nil
}
