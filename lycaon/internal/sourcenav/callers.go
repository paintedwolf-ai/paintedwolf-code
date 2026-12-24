package sourcenav

import (
	"context"
	"slices"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/optionalwork"
	"github.com/lycaon/lycaon/pkg/api"
)

// CallersQuestion asks where one function is called.
type CallersQuestion struct {
	RootID string
	// Path is the file that declares the function, or did before the edit.
	Path string
	Name string
	// Line is where the file declares the function, or zero when it is gone.
	// The calls of a function that is gone are those that now lead nowhere.
	Line     int
	MaxFiles int
	MaxBytes int
}

// CallersOutcome says what an answer can be taken for.
type CallersOutcome int

const (
	// CallersUnknown is the answer when nothing could be looked up. It never
	// means that nothing calls the function.
	CallersUnknown CallersOutcome = iota
	// CallersFound holds every call.
	CallersFound
	// CallersInPart holds the calls that were found, beside files that could
	// be read only in part.
	CallersInPart
	// CallersTooMany says that more files mention the name than may be read.
	CallersTooMany
)

// CallSite is one call. Uncertain marks a call with the function's name whose
// source does not decide which function it means.
type CallSite struct {
	Path      string
	Line      int
	Uncertain bool
}

// CallersAnswer answers a CallersQuestion.
type CallersAnswer struct {
	Outcome CallersOutcome
	Sites   []CallSite
	// Mentions counts the files that hold the name.
	Mentions int
	// InPart counts the files that were read only in part.
	InPart    int
	FilesRead int
	BytesRead int
}

// FindCallers asks the source graph.
type FindCallers func(context.Context, CallersQuestion) CallersAnswer

type editedFunction struct {
	changedFunction
	rootID, path string
}

type rootedPath struct{ rootID, path string }

// maxListedCalls is more than a note has room for with ordinary paths.
const maxListedCalls = 8

// evaluateCallers names the calls of one function that the result changed: the
// first that has any, a removed one before the others. The calls of a changed
// function in the files edited with it are no news.
func (s *Service) evaluateCallers(ctx context.Context, in EvaluateInput, available int, claimed map[claim]struct{}) (Note, claim, bool) {
	if s.callers == nil || !in.EnabledPolicies[PolicyCallers] || len(in.Observation.Edits) == 0 {
		return Note{}, claim{}, false
	}
	functions, _ := optionalwork.Do(ctx, "source_nav.changed_functions", func() []editedFunction {
		return editedFunctions(ctx, in.Observation.Edits)
	})
	edited := make(map[rootedPath]bool, len(in.Observation.Edits))
	for _, edit := range in.Observation.Edits {
		edited[rootedPath{edit.RootID, edit.Path}] = true
	}
	var many Note
	var manyClaim claim
	files, bytes := MaxCallerFiles, MaxCallerBytes
	for _, f := range functions {
		about := claim{
			policy: PolicyCallers, sessionID: in.SessionID, turnID: in.TurnID, callerID: in.CallerID,
			rootID: f.rootID, path: f.path, name: f.name, removed: f.removed(),
		}
		if _, given := claimed[about]; given {
			continue
		}
		if ctx.Err() != nil {
			return Note{}, claim{}, false
		}
		answer := s.callers(ctx, CallersQuestion{RootID: f.rootID, Path: f.path, Name: f.name, Line: f.line, MaxFiles: files, MaxBytes: bytes})
		files, bytes = max(0, files-answer.FilesRead), max(0, bytes-answer.BytesRead)
		switch answer.Outcome {
		case CallersFound, CallersInPart:
			sites := slices.DeleteFunc(slices.Clone(answer.Sites), func(at CallSite) bool {
				return !f.removed() && edited[rootedPath{f.rootID, at.Path}]
			})
			if summary := sitesSummary(ctx, f, sites, answer.InPart, len(functions), available); summary != "" {
				return Note{Policy: PolicyCallers, Variant: VariantCallers, Summary: summary, Path: f.path}, about, true
			}
		case CallersTooMany:
			if many.Summary == "" {
				many = Note{Policy: PolicyCallers, Variant: VariantManyFiles, Path: f.path, Summary: callersSummary(ctx, f, len(functions), available,
					map[string]any{"files": answer.Mentions})}
				manyClaim = about
			}
		}
	}
	return many, manyClaim, many.Summary != ""
}

func editedFunctions(ctx context.Context, edits []api.FileEditSnapshot) []editedFunction {
	var out []editedFunction
	left := MaxInvocationParseBytes
	for _, edit := range edits {
		if edit.RootID == "" || edit.Before == nil {
			continue
		}
		if left -= len(*edit.Before) + len(edit.After); left < 0 {
			break
		}
		for _, f := range changedFunctions(ctx, edit) {
			out = append(out, editedFunction{f, edit.RootID, edit.Path})
		}
	}
	removed := slices.DeleteFunc(slices.Clone(out), func(f editedFunction) bool { return !f.removed() })
	return append(removed, slices.DeleteFunc(out, editedFunction.removed)...)
}

// sitesSummary lists as many calls as fit and counts the rest.
func sitesSummary(ctx context.Context, f editedFunction, sites []CallSite, inPart, changed, available int) string {
	certain := slices.DeleteFunc(slices.Clone(sites), func(at CallSite) bool { return at.Uncertain })
	listed, uncertain := certain, len(sites)-len(certain)
	if len(certain) == 0 {
		listed, uncertain = sites, 0
	}
	places := make([]string, 0, maxListedCalls)
	var layouts []map[string]any
	for _, at := range listed[:min(len(listed), maxListedCalls)] {
		places = append(places, sanitizeDisplay(at.Path)+":"+strconv.Itoa(at.Line))
		layouts = slices.Insert(layouts, 0, map[string]any{
			"places": strings.Join(places, ", "), "more": len(listed) - len(places), "certain": len(certain) > 0, "uncertain": uncertain, "in_part": inPart,
		})
	}
	return callersSummary(ctx, f, changed, available, layouts...)
}

func callersSummary(ctx context.Context, f editedFunction, changed, available int, layouts ...map[string]any) string {
	if len(layouts) == 0 {
		return ""
	}
	return fitSummary(ctx, PolicyCallers, "source-nav/write", map[string]any{
		"options": layouts, "name": sanitizeDisplay(f.name), "path": sanitizeDisplay(f.path), "removed": f.removed(), "changed": changed,
	}, available)
}
