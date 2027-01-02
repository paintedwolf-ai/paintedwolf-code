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
		{"gate one hold after another", "func Use() { w.Inspect(); w.Inspect() }", invariantstest.Passes},
		{"gate held folder reads without asking", "func Use(h w.HeldFolder) { w.InspectHeld(h) }", invariantstest.Passes},
		{"gate callback with held folder reads without asking", "func Use() { w.WithHeld(func(h w.HeldFolder) { w.InspectHeld(h) }) }", invariantstest.Passes},
		{"gate function receiving held folder asks for gate", "func Use(h w.HeldFolder) { w.Inspect() }", invariantstest.Violates},
		{"gate callback receiving held folder asks for gate", "func Use() { w.WithHeld(func(h w.HeldFolder) { w.Inspect() }) }", invariantstest.Violates},
		{"gate callback reaches gate through helper", "func Use() { w.WithHeld(func(h w.HeldFolder) { askGate() }) }", invariantstest.Violates},
		{"gate hold handed over asks again", "func Use() { defer w.Enter()(); w.Inspect() }", invariantstest.Violates},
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
				"lycaon/internal/workspace/folder_use.go": `package workspace

type HeldFolder struct{ root string }

func holdFolder(root string) func() { return func() {} }

func tryHoldFolder(root string) (HeldFolder, func(), error) { return HeldFolder{root: root}, func() {}, nil }

func Enter() func() { return holdFolder("root") }

func Inspect() { defer holdFolder("root")() }

func InspectHeld(HeldFolder) {}

func WithHeld(fn func(HeldFolder)) {
	held, leave, _ := tryHoldFolder("root")
	defer leave()
	fn(held)
}
`,
				"lycaon/internal/archive/use.go": `package archive

import (
	b "github.com/lycaon/lycaon/internal/bloblifecycle"
	w "github.com/lycaon/lycaon/internal/workspace"
)

type store struct{}

func (store) clean() { change() }

func change() { b.Folders().Lock(); b.AcquirePublication()() }

func retain() func() { folders := b.Folders(); folders.RLock(); return folders.RUnlock }

func run(f func()) { f() }

func askGate() { w.Inspect() }

` + tc.body + "\n",
			}), rule)
			invariantstest.Expect(t, result, tc.want, 0)
		})
	}
}
