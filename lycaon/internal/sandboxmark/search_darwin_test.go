//go:build darwin

package sandboxmark

import (
	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/osprocess"
)

// A search that finds nobody is taken as proof, so each listing here is followed
// by what can happen before its processes are asked.
func TestASearchFindsNobodyOnlyWhenNobodyIsUnderTheMark(t *testing.T) {
	marked, child, plain := osprocess.Incarnation{PID: 101, Start: 1}, osprocess.Incarnation{PID: 102, Start: 2}, osprocess.Incarnation{PID: 200, Start: 3}
	unlisted, unanswered := errors.New("no process table"), errors.New("no answer")
	for name, tc := range map[string]struct {
		// after changes the machine once listing n has been taken.
		after  func(n int, running map[osprocess.Incarnation]bool) error
		silent bool
		found  []osprocess.Incarnation
		fails  bool
		cause  error
	}{
		"nothing changes": {found: []osprocess.Incarnation{marked}},
		"it starts another and ends before it is asked": {after: func(n int, running map[osprocess.Incarnation]bool) error {
			if n == 1 {
				delete(running, marked)
				running[child] = true
			}
			return nil
		}, found: []osprocess.Incarnation{child}},
		"it ends before it is asked": {after: func(_ int, running map[osprocess.Incarnation]bool) error { delete(running, marked); return nil }},
		"processes keep starting": {after: func(n int, running map[osprocess.Incarnation]bool) error {
			delete(running, marked)
			running[osprocess.Incarnation{PID: 1000 + n, Start: 4}] = true
			return nil
		}, fails: true},
		"a listing fails":           {after: func(int, map[osprocess.Incarnation]bool) error { return unlisted }, fails: true, cause: unlisted},
		"a process gives no answer": {silent: true, fails: true, cause: unanswered},
	} {
		t.Run(name, func(t *testing.T) {
			running := map[osprocess.Incarnation]bool{marked: true, plain: true}
			listings := 0
			found, err := underMarks(func() ([]osprocess.Incarnation, error) {
				listings++
				var listed []osprocess.Incarnation
				for inc := range running {
					listed = append(listed, inc)
				}
				if tc.after != nil {
					return listed, tc.after(listings, running)
				}
				return listed, nil
			}, func(pid int) (bool, error) {
				if tc.silent {
					return false, unanswered
				}
				// One that has ended is denied like any other sandboxed process.
				return running[marked] && pid == marked.PID || running[child] && pid == child.PID, nil
			})
			if (err != nil) != tc.fails || tc.cause != nil && !errors.Is(err, tc.cause) {
				t.Errorf("the search reported %v, want a failure: %t, caused by %v", err, tc.fails, tc.cause)
			}
			if !slices.Equal(found, tc.found) {
				t.Errorf("found %v, want %v", found, tc.found)
			}
		})
	}
}
