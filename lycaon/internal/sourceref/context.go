// Package sourceref carries source locations through model context projections.
package sourceref

import (
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/pkg/api"
)

func Key(t api.NavigationTarget) string {
	return t.ProjectID + "\x00" + t.RootID + "\x00" + t.RepoID + "\x00" + t.WorktreeID + "\x00" + t.WorkerID + "\x00" + t.Path + "\x00" + t.FileID + "\x00" + t.Revision
}

// Merge preserves truncation from each input context.
func Merge(contexts ...*api.SourceContext) *api.SourceContext {
	out := &api.SourceContext{Locations: []api.NavigationTarget{}}
	seen := map[string]bool{}
	for _, context := range contexts {
		if context == nil {
			continue
		}
		out.Truncated = out.Truncated || context.Truncated
		for _, target := range context.Locations {
			key := Key(target)
			if !Valid(target) || seen[key] {
				continue
			}
			if len(out.Locations) == api.MaxSourceContextLocations {
				out.Truncated = true
				continue
			}
			seen[key] = true
			out.Locations = append(out.Locations, target)
		}
	}
	sort.Slice(out.Locations, func(i, j int) bool {
		a, b := out.Locations[i], out.Locations[j]
		if a.ProjectID != b.ProjectID {
			return a.ProjectID < b.ProjectID
		}
		if a.RootID != b.RootID {
			return a.RootID < b.RootID
		}
		if a.WorktreeID != b.WorktreeID {
			return a.WorktreeID < b.WorktreeID
		}
		if a.WorkerID != b.WorkerID {
			return a.WorkerID < b.WorkerID
		}
		if a.Path != b.Path {
			return a.Path < b.Path
		}
		if a.FileID != b.FileID {
			return a.FileID < b.FileID
		}
		return a.Revision < b.Revision
	})
	return out
}

func Valid(t api.NavigationTarget) bool {
	return t.ProjectID != "" && t.RootID != "" && t.Path != "" && len(t.Path) <= 4096 &&
		len(t.Revision) <= 128 && !strings.ContainsAny(t.Revision, "\x00\r\n") &&
		!strings.ContainsAny(t.Path, "\\\x00\r\n") && !strings.HasPrefix(t.Path, "/") &&
		path.Clean(t.Path) == t.Path && t.Path != ".." && !strings.HasPrefix(t.Path, "../") &&
		(t.EntryKind == api.NavigationEntryKindFile || t.EntryKind == api.NavigationEntryKindFolder) &&
		(t.FileID == "" || (t.EntryKind == api.NavigationEntryKindFile && t.WorkerID == ""))
}

var identifierRE = regexp.MustCompile(`[-\p{L}\p{N}_@./\\${}]+`)
var quotedRE = regexp.MustCompile("\"(?:[^\"\\\\]|\\\\.)*\"|`[^`\r\n]+`|<[^<>\r\n]+>")

type mentionSource struct {
	value  string
	quoted bool
}

type identifiers map[string][]mentionSource

func identify(content string, areas projectroot.SessionAreas) identifiers {
	out := identifiers{}
	add := func(value string, quoted bool) {
		value = strings.ReplaceAll(value, "\\", "/")
		value = strings.TrimRight(value, ".,")
		value = strings.TrimRight(value, "/")
		name := path.Base(value)
		out[name] = append(out[name], mentionSource{value: value, quoted: quoted})
		if mapped, ok := areas.ToOutsideRel(value); ok {
			if mappedBase := path.Base(mapped); mappedBase != name {
				out[mappedBase] = append(out[mappedBase], mentionSource{value: value, quoted: quoted})
			}
		}
	}
	for _, token := range identifierRE.FindAllString(content, -1) {
		add(token, false)
	}
	for _, quoted := range quotedRE.FindAllString(content, -1) {
		value := quoted[1 : len(quoted)-1]
		if quoted[0] == '"' {
			if decoded, err := strconv.Unquote(quoted); err == nil {
				value = decoded
			}
		}
		if address, ok := ParseLineAddress(value); ok && address.Path != "" {
			value = address.Path
		}
		add(value, true)
	}
	return out
}

func (names identifiers) retain(context *api.SourceContext, areas projectroot.SessionAreas) *api.SourceContext {
	out := &api.SourceContext{Locations: []api.NavigationTarget{}}
	if context == nil {
		return out
	}
	out.Truncated = context.Truncated
	for _, target := range context.Locations {
		isExtensionlessRoot := !strings.Contains(target.Path, "/") && !strings.Contains(path.Base(target.Path), ".")
		for _, token := range names[path.Base(target.Path)] {
			if isExtensionlessRoot && !token.quoted && !strings.HasPrefix(token.value, "./") && !strings.Contains(token.value, "/") {
				continue
			}
			if pathMentionMatches(token.value, target.Path, areas) {
				out.Locations = append(out.Locations, target)
				break
			}
		}
	}
	return out
}

func pathMentionMatches(token, target string, areas projectroot.SessionAreas) bool {
	if _, _, ok := projectroot.SessionAddress(token); ok {
		mapped, mappedOK := areas.ToOutsideRel(token)
		return mappedOK && mapped == target
	}
	if strings.HasPrefix(token, "./") {
		return strings.TrimPrefix(token, "./") == target
	}
	if strings.HasPrefix(token, "@") {
		_, relative, qualified := strings.Cut(token, "/")
		return qualified && relative == target
	}
	if strings.HasPrefix(token, "/") {
		return strings.HasSuffix(token, "/"+target)
	}
	return token == target || strings.HasSuffix(target, "/"+token)
}

// Mentioned retains existing identities only; text cannot introduce a new location.
func Mentioned(context *api.SourceContext, content string) *api.SourceContext {
	return MentionedWithAreas(context, content, projectroot.SessionAreas{})
}

// MentionedWithAreas retains existing identities using areas to resolve
// session-area addresses without touching the filesystem.
func MentionedWithAreas(context *api.SourceContext, content string, areas projectroot.SessionAreas) *api.SourceContext {
	if context == nil || len(context.Locations) == 0 {
		return (identifiers{}).retain(context, areas)
	}
	return identify(content, areas).retain(context, areas)
}

// ForResponse selects identities present in both the response and fitted request
// before applying the location limit.
func ForResponse(messages []api.Message, response string) *api.SourceContext {
	return ForResponseWithAreas(messages, response, projectroot.SessionAreas{}, nil)
}

// ForResponseWithAreas selects identities present in both the response and fitted
// request, mapping session-area addresses against responseAreas for the response
// and each message's owning session area (child session for delivered worker
// summaries, otherwise responseAreas) for input messages.
func ForResponseWithAreas(
	messages []api.Message,
	response string,
	responseAreas projectroot.SessionAreas,
	areasForSession func(sessionID string) projectroot.SessionAreas,
) *api.SourceContext {
	names := identify(response, responseAreas)
	contexts := make([]*api.SourceContext, 0, len(messages))
	for _, message := range messages {
		selected := names.retain(message.SourceContext, responseAreas)
		if len(selected.Locations) > 0 {
			msgAreas := responseAreas
			if message.WorkerSummary != nil && strings.TrimSpace(message.WorkerSummary.ChildSessionID) != "" && areasForSession != nil {
				msgAreas = areasForSession(strings.TrimSpace(message.WorkerSummary.ChildSessionID))
			}
			selected = MentionedWithAreas(selected, message.Content, msgAreas)
		}
		contexts = append(contexts, selected)
	}
	return Merge(contexts...)
}
