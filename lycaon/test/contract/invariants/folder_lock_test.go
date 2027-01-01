package invariants_test

import (
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/forbiddencalls"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

func TestAFolderHolderNeverAsksForFolders(t *testing.T) {
	t.Parallel()
	rule := invariantstest.Rule(t, forbiddencalls.Family, "a-folder-holder-never-asks-for-folders")
	for _, tc := range []struct {
		name, body string
		want       invariantstest.Outcome
	}{
		{"one hold after another", "func Use() { change(); change() }", invariantstest.Passes},
		{"publication before a removal", "func Use() { defer b.AcquirePublication()(); change() }", invariantstest.Passes},
		{"archive that publishes", "func Use() { defer retain()(); b.AcquirePublication()() }", invariantstest.Passes},
		{"same function", "func Use() { b.Folders().RLock(); b.Folders().Lock() }", invariantstest.Violates},
		{"through a method", "func Use() { b.Folders().RLock(); store{}.clean() }", invariantstest.Violates},
		{"hold handed over", "func Use() { defer retain()(); change() }", invariantstest.Violates},
		{"passed on as a value", "func Use() { b.Folders().RLock(); run(change) }", invariantstest.Violates},
		{"reclamation", "func Use() { if release, ok := b.TryReclaim(); ok { defer release(); change() } }", invariantstest.Violates},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			result := invariants.Evaluate(invariantstest.Fixture(t, map[string]string{
				"lycaon/internal/bloblifecycle/lifecycle.go": `package bloblifecycle

import "sync"

var bodies, folders sync.RWMutex

func Folders() *sync.RWMutex { return &folders }

func AcquirePublication() func() { bodies.RLock(); return bodies.RUnlock }

func TryReclaim() (func(), bool) { return bodies.Unlock, bodies.TryLock() }
`,
				"lycaon/internal/archive/use.go": `package archive

import b "github.com/lycaon/lycaon/internal/bloblifecycle"

type store struct{}

func (store) clean() { change() }

func change() { b.Folders().Lock(); b.AcquirePublication()() }

func retain() func() { folders := b.Folders(); folders.RLock(); return folders.RUnlock }

func run(f func()) { f() }

` + tc.body + "\n",
			}), rule)
			invariantstest.Expect(t, result, tc.want, 0)
		})
	}
}
