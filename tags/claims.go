package tags

import "sort"

// legacyOwner is one tool's ownership tag from before ManagedBy: Key, with
// Value when set, else with any non-empty value.
type legacyOwner struct {
	tool  Tool
	key   string
	value string
}

// legacyOwners are the ownership tags each tool wrote before ManagedBy, and
// some still write (libs#87). Until spawn v0.186.0 (spawn#1800), spawn's
// library (pkg/aws buildIAMTags) added spawn:managed=true and
// spawn:created-by to every IAM resource it created, for any caller.
var legacyOwners = []legacyOwner{
	{ToolSpawn, "spawn:managed", "true"},
	{ToolSpawn, "spawn:created-by", ""},
	{ToolLagotto, "lagotto:managed", ""},
	{ToolCalque, "calque:managed", "true"},
}

// claim is one tool's claim on a resource and the tag that makes it.
type claim struct {
	tool Tool
	key  string
}

// claims is Claims with the tag behind each claim: ManagedBy, or the tool's
// first legacy tag in legacyOwners order.
func claims(t map[string]string) []claim {
	if v := t[ManagedBy]; v != "" {
		return []claim{{Tool(v), ManagedBy}}
	}
	var out []claim
	seen := map[Tool]bool{}
	for _, l := range legacyOwners {
		v, ok := t[l.key]
		if !ok || v == "" || (l.value != "" && v != l.value) || seen[l.tool] {
			continue
		}
		seen[l.tool] = true
		out = append(out, claim{l.tool, l.key})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].tool < out[j].tool })
	return out
}

// Claims returns every tool that t claims a resource for, sorted and once
// each.
//
// A non-empty ManagedBy is the claim: the tool it names, alone, whatever
// legacy ownership tags t also carries. ManagedBy is the ownership tag, and
// a legacy tag beside it says nothing about who owns the resource now.
// spawn's legacy pair is the case in the wild: spawn's library stamped it on
// IAM it created for other tools (calque's real-run roles and profiles,
// lagotto's instance profiles), beside their ManagedBy.
//
// With no ManagedBy (or an empty one), each tool one of whose legacy
// ownership tags t carries claims it: spawn:managed=true or
// spawn:created-by, lagotto:managed, calque:managed=true. Two tools' legacy
// tags are two claims. A nil map claims for none.
func Claims(t map[string]string) []Tool {
	cs := claims(t)
	out := make([]Tool, len(cs))
	for i, c := range cs {
		out[i] = c.tool
	}
	return out
}

// ClaimedByOther reports whether t claims a resource for a tool other than
// tool (see Claims), and the first such, in Claims order, with the tag that
// makes its claim: ManagedBy, or that tool's legacy tag (the first it
// carries of spawn:managed, spawn:created-by, lagotto:managed,
// calque:managed). So it reports a ManagedBy naming another tool
// (ToolShared included), and, on a resource with no ManagedBy, another
// tool's legacy tag. A resource tagged ManagedBy=tool is claimed by no
// other, whatever legacy tags it carries.
//
// The rule (libs#87): a tool never adds its ownership tags to a resource
// ClaimedByOther reports for it, never rewrites another tool's ManagedBy,
// and never deletes it (footprint.Deletable refuses it). Where two tools
// claim one resource, neither does any of these. For a back-fill, that
// means a tool may add its tags to a resource tagged ManagedBy=<itself>,
// even beside another tool's legacy tag, and to one that carries only its
// own legacy tags; never to one whose ManagedBy names another tool, nor to
// one with no ManagedBy and another tool's legacy tag.
func ClaimedByOther(t map[string]string, tool Tool) (other Tool, key string, ok bool) {
	for _, c := range claims(t) {
		if c.tool != tool {
			return c.tool, c.key, true
		}
	}
	return "", "", false
}
