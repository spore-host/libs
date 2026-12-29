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
// some still write (libs#87). spawn's library (pkg/aws buildIAMTags) adds
// spawn:managed=true and spawn:created-by to every IAM resource it creates,
// for any caller.
var legacyOwners = []legacyOwner{
	{ToolSpawn, "spawn:managed", "true"},
	{ToolSpawn, "spawn:created-by", ""},
	{ToolLagotto, "lagotto:managed", ""},
	{ToolCalque, "calque:managed", "true"},
}

// Claims returns every tool that t names as an owner, sorted and once each:
// the tool ManagedBy names, and each tool one of whose legacy ownership tags
// t carries (spawn:managed=true or spawn:created-by, lagotto:managed,
// calque:managed=true). A nil map names none.
func Claims(t map[string]string) []Tool {
	seen := map[Tool]bool{}
	if v := t[ManagedBy]; v != "" {
		seen[Tool(v)] = true
	}
	for _, l := range legacyOwners {
		v, ok := t[l.key]
		if !ok || v == "" || (l.value != "" && v != l.value) {
			continue
		}
		seen[l.tool] = true
	}
	out := make([]Tool, 0, len(seen))
	for tool := range seen {
		out = append(out, tool)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// ClaimedByOther reports whether t names an owner other than tool, and the
// first such (in Claims order): a ManagedBy naming another tool (ToolShared
// included), or another tool's legacy ownership tag (see Claims).
//
// The rule (libs#87): a tool never adds its ownership tags to a resource
// ClaimedByOther reports for it, and never rewrites another tool's
// ManagedBy, so a back-fill cannot make another tool's resource its own.
// Where two tools claim one resource, neither may treat it as solely its
// own.
//
// It does not yet bar deletion (footprint.Deletable, which requires
// ManagedBy to name the tool, is unchanged): spawn's library stamps its
// legacy tags on what it creates for other tools (calque's real-run role
// and profile carry spawn:managed=true beside ManagedBy=calque), so
// refusing those would leave the owner unable to remove its own resources.
// Deletion follows once spawn stamps only its own resources.
func ClaimedByOther(t map[string]string, tool Tool) (Tool, bool) {
	for _, c := range Claims(t) {
		if c != tool {
			return c, true
		}
	}
	return "", false
}
