package promptsource

import (
	"fmt"
	"reflect"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/policycode/policycodetest"
	"github.com/lycaon/lycaon/pkg/api"
)

type raisedEntry struct {
	code    policycode.Code
	subject *api.FeedbackSubject
}

// Over raised feedback lists, every subset of them replaced by post-tool
// delivery, and post-tool code-only facts in either order: each replaced entry
// takes the screened details in its own place, the others keep theirs, raised
// code order leads, every post-tool code survives once, and no replaced code
// gains an empty duplicate.
func TestMergePostToolFactsOverReplacementsAndCodeOnlyFacts(t *testing.T) {
	s1 := &api.FeedbackSubject{Kind: "file", ID: "a.go"}
	s2 := &api.FeedbackSubject{Kind: "file", ID: "b.go"}
	codeA, codeB := policycodetest.Declare(t, "CODE_A"), policycodetest.Declare(t, "CODE_B")
	codeC, codeD := policycodetest.Declare(t, "CODE_C"), policycodetest.Declare(t, "CODE_D")
	pool := []raisedEntry{{codeA, s1}, {codeA, s2}, {codeB, nil}}
	var raisedLists [][]raisedEntry
	for _, perm := range [][]int{{0}, {2}, {0, 1}, {1, 0}, {0, 2}, {2, 0}, {0, 1, 2}, {2, 1, 0}, {1, 2, 0}} {
		var list []raisedEntry
		for _, i := range perm {
			list = append(list, pool[i])
		}
		raisedLists = append(raisedLists, list)
	}
	codeOnlySets := [][]policycode.Code{nil, {codeC}, {codeC, codeD}, {codeD, codeC}}
	for _, raisedList := range raisedLists {
		raised := guidance.ToolResultFacts{}
		for i, e := range raisedList {
			raised = raised.WithFeedback(e.code, map[string]any{"raw": fmt.Sprintf("raw-%d", i)}, e.subject)
		}
		for mask := range 1 << len(raisedList) {
			for _, codeOnly := range codeOnlySets {
				post := guidance.ToolResultFacts{}
				replaced := map[int]bool{}
				for i, e := range raisedList {
					if mask&(1<<i) == 0 {
						continue
					}
					replaced[i] = true
					post.Feedback = append(post.Feedback, api.ToolFeedback{Code: e.code.String(), Details: map[string]any{"raw": fmt.Sprintf("screened-%d", i)}, Subject: e.subject})
					if !slices.Contains(post.Codes, e.code) {
						post.Codes = append(post.Codes, e.code)
					}
					post.Rendered = append(post.Rendered, e.code)
					post = post.WithReplacedFeedback(e.code.String(), e.subject)
				}
				for _, code := range codeOnly {
					if !slices.Contains(post.Codes, code) {
						post.Codes = append(post.Codes, code)
					}
				}
				label := fmt.Sprintf("raised=%v mask=%b codeOnly=%v", raisedList, mask, codeOnly)
				merged := mergePostToolFacts(raised, post)

				if len(merged.Feedback) < len(raised.Feedback) {
					t.Fatalf("%s: feedback shrank to %+v", label, merged.Feedback)
				}
				for i, e := range raisedList {
					got := merged.Feedback[i]
					want := fmt.Sprintf("raw-%d", i)
					if replaced[i] {
						want = fmt.Sprintf("screened-%d", i)
					}
					if got.Code != e.code.String() || !reflect.DeepEqual(got.Subject, e.subject) || got.Details["raw"] != want {
						t.Fatalf("%s: entry %d = %+v, want %s %v with %s", label, i, got, e.code, e.subject, want)
					}
				}
				if !slices.Equal(merged.Codes[:len(raised.Codes)], raised.Codes) {
					t.Fatalf("%s: codes %v lost the raised order %v", label, merged.Codes, raised.Codes)
				}
				for _, code := range post.Codes {
					if n := countOf(merged.Codes, code); n != 1 {
						t.Fatalf("%s: code %s appears %d times in %v", label, code, n, merged.Codes)
					}
				}
				for _, extra := range merged.Feedback[len(raised.Feedback):] {
					if slices.ContainsFunc(raisedList, func(e raisedEntry) bool { return e.code.String() == extra.Code }) {
						t.Fatalf("%s: raised code %s gained a duplicate entry %+v", label, extra.Code, extra)
					}
				}
			}
		}
	}
}

func countOf(codes []policycode.Code, code policycode.Code) int {
	n := 0
	for _, c := range codes {
		if c == code {
			n++
		}
	}
	return n
}
