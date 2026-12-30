package footprint

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/spore-host/libs/tags"
)

// NamePattern is one of a tool's registered resource names: resources of
// Type (or of any type, if Type is empty) whose Name matches Pattern in full.
type NamePattern struct {
	Type    string
	Pattern *regexp.Regexp
}

// NewPattern compiles expr as a whole-name match (it is anchored at both
// ends) for resources of type typ ("" for any type).
func NewPattern(typ, expr string) (NamePattern, error) {
	re, err := regexp.Compile(`^(?:` + expr + `)$`)
	if err != nil {
		return NamePattern{}, fmt.Errorf("footprint: name pattern %q: %w", expr, err)
	}
	return NamePattern{Type: typ, Pattern: re}, nil
}

// MustPattern is NewPattern for patterns fixed at compile time; it panics on
// a bad expression.
func MustPattern(typ, expr string) NamePattern {
	p, err := NewPattern(typ, expr)
	if err != nil {
		panic(err)
	}
	return p
}

// Matches reports whether r's type and name match p.
func (p NamePattern) Matches(r Resource) bool {
	return p.Pattern != nil && (p.Type == "" || p.Type == r.Type) && p.Pattern.MatchString(r.Name)
}

// BoundaryPolicyName is the permission boundary that `spawn setup-account`
// installs (path /spore-host/). It is the one piece of spore.host meant to
// outlive every teardown, and only `spawn setup-account --remove` deletes it.
const BoundaryPolicyName = "spawn-instance-boundary"

// IsBoundary reports whether r is the spore-host/spawn-instance-boundary
// policy, by ARN or by type and name.
func IsBoundary(r Resource) bool {
	return strings.HasSuffix(r.ARN, ":policy/spore-host/"+BoundaryPolicyName) ||
		(r.Type == "AWS::IAM::ManagedPolicy" && r.Name == BoundaryPolicyName)
}

// The tags CloudFormation puts on what a stack creates, on the types it tags
// (not every type carries them, and an EventBridge Scheduler schedule takes
// no tags at all). Their aws: prefix is reserved: nothing but CloudFormation
// sets them, and nothing can remove them, so they stay on what a deleted
// stack retained.
const (
	StackNameTag = "aws:cloudformation:stack-name"
	StackIDTag   = "aws:cloudformation:stack-id"
)

// ReasonInUse is Deletable's reason for refusing a resource of class active.
const ReasonInUse = "in use"

// TaggedStack returns the CloudFormation stack r's tags name: its name, from
// aws:cloudformation:stack-name or else from the stack ID in
// aws:cloudformation:stack-id (arn:...:stack/<name>/<uuid>), and that ID
// ("" when the tags carry none). ok is false when they name no stack.
func TaggedStack(r Resource) (name, id string, ok bool) {
	name = strings.TrimSpace(r.Tags[StackNameTag])
	id = strings.TrimSpace(r.Tags[StackIDTag])
	if name == "" && id != "" {
		name = id // an ID that does not parse still names a stack
		if _, rest, found := strings.Cut(id, ":stack/"); found {
			if n, _, _ := strings.Cut(rest, "/"); n != "" {
				name = n
			}
		}
	}
	return name, id, name != ""
}

// OwningStack returns the name of the CloudFormation stack that owns r: the
// one its tags name (TaggedStack), unless r.StackReleased says the tool found
// that stack no longer holds it. "" if no stack owns it.
//
// It sees only the tags and StackReleased. What a stack made of a type it
// does not tag is not found here: a tool that finds it in the stack's
// resources must class it itself (permanent, say).
func OwningStack(r Resource) string {
	name, id, ok := TaggedStack(r)
	if !ok {
		return ""
	}
	if rel := strings.TrimSpace(r.StackReleased); rel != "" && (rel == id || rel == name) {
		return ""
	}
	return name
}

// StackReason is Deletable's reason for refusing a resource the
// CloudFormation stack named stack owns.
func StackReason(stack string) string {
	return "owned by CloudFormation stack " + stack + "; delete or update the stack"
}

// ClaimedReason is Deletable's reason for refusing a resource that the tool
// other also claims, by the tag key (tags.ClaimedByOther).
func ClaimedReason(other tags.Tool, key string) string {
	return "also claimed by " + string(other) + " (" + key + ")"
}

// Deletable is the delete guard. It reports true only if every one of these
// holds, and otherwise the first that fails, as the reason:
//
//   - its ownership is tagged (a legacy-name match is never deleted);
//   - no other tool claims it (tags.ClaimedByOther): its
//     spore-host:managed-by names no other tool and, when it has none, it
//     carries no other tool's legacy ownership tag. Where two tools claim
//     one resource, neither deletes it (ClaimedReason, which names the
//     other tool). spore-host:managed-by=<tool> is the claim, so another
//     tool's legacy tag beside it (spawn's spawn:managed=true on calque's
//     real-run role) does not stop the tool;
//   - it is tagged spore-host:managed-by=<tool>;
//   - it is not part of the tool's service machinery (role=service);
//   - it is not tagged spore-host:permanent=true, and is not the account's
//     spawn-instance-boundary policy;
//   - its class is a known one, and not user-data or permanent;
//   - no CloudFormation stack owns it (OwningStack): removing it would
//     drift the stack, whose next update, and perhaps its delete, would
//     fail on it, so it is left to the stack (StackReason). Its class is
//     unchanged;
//   - its class is not active: what is in use is never deleted
//     (ReasonInUse);
//   - its name matches one of patterns.
//
// So only litter and residue are ever deletable. A resource classed active
// is refused, and Execute then skips everything it depends on too. A
// resource in use only by what the same teardown deletes first (a policy
// attached only to roles in the plan) is not active for this purpose: class
// it residue or litter, with DependsOn on its holders, and Execute deletes
// it after them, or skips it if one stays.
func Deletable(r Resource, tool tags.Tool, patterns []NamePattern) (bool, string) {
	ok, why, _ := judge(r, tool, patterns)
	return ok, why
}

// judge is Deletable, and also whether the refusal is ReasonInUse: the one
// rule that stops holding once the resource is idle.
func judge(r Resource, tool tags.Tool, patterns []NamePattern) (ok bool, why string, inUse bool) {
	switch {
	case tool == "":
		return false, "no tool given", false
	case r.Ownership != OwnershipTagged:
		return false, fmt.Sprintf("ownership is %q: only resources tagged %s=%s are deleted; name matches are reported only", r.Ownership, tags.ManagedBy, tool), false
	}
	if other, key, claimed := tags.ClaimedByOther(r.Tags, tool); claimed {
		return false, ClaimedReason(other, key), false
	}
	switch {
	case !tags.IsManagedBy(r.Tags, tool):
		return false, fmt.Sprintf("not tagged %s=%s", tags.ManagedBy, tool), false
	case tags.IsService(r.Tags):
		return false, fmt.Sprintf("part of %s's own service (%s=%s)", tool, tags.Role, tags.RoleService), false
	case tags.IsPermanent(r.Tags):
		return false, fmt.Sprintf("tagged %s=%s", tags.Permanent, tags.PermanentTrue), false
	case IsBoundary(r):
		return false, "the account's " + BoundaryPolicyName + " policy is permanent", false
	}
	switch r.Class {
	case ClassLitter, ClassResidue, ClassActive:
	case ClassUserData, ClassPermanent:
		return false, fmt.Sprintf("class %s is never deleted by teardown", r.Class), false
	default:
		return false, fmt.Sprintf("class %q is not a known class", r.Class), false
	}
	if stack := OwningStack(r); stack != "" {
		return false, StackReason(stack), false
	}
	if r.Class == ClassActive {
		return false, ReasonInUse, true
	}
	for _, p := range patterns {
		if p.Matches(r) {
			return true, "", false
		}
	}
	return false, fmt.Sprintf("name %q matches none of %s's patterns for %s", r.Name, tool, r.Type), false
}
