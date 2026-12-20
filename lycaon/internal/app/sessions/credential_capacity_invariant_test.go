package sessions

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/descriptors"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/testutil"
)

// scriptedCapacity is a descriptor controller whose refusals the test opens
// and closes. Refusing one class models the budget refusing its grants; an
// OS refusal latches pressure on every class, as the process controller does.
type scriptedCapacity struct {
	mu        sync.Mutex
	refused   map[descriptors.Class]bool
	pressure  bool
	freed     chan struct{}
	requested map[descriptors.Class]bool
}

func newScriptedCapacity() *scriptedCapacity {
	return &scriptedCapacity{refused: map[descriptors.Class]bool{}, freed: make(chan struct{}), requested: map[descriptors.Class]bool{}}
}

func (c *scriptedCapacity) refusesLocked(class descriptors.Class) bool {
	return c.pressure || c.refused[class]
}

func (c *scriptedCapacity) TryAcquire(class descriptors.Class, _ int) (*descriptors.Lease, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.requested[class] = true
	return nil, !c.refusesLocked(class)
}

func (c *scriptedCapacity) Acquire(ctx context.Context, class descriptors.Class, _ int) (*descriptors.Lease, error) {
	for {
		c.mu.Lock()
		if !c.refusesLocked(class) {
			c.mu.Unlock()
			return nil, nil
		}
		freed := c.freed
		c.mu.Unlock()
		select {
		case <-freed:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (c *scriptedCapacity) NoteError(err error) descriptors.Limit {
	kind := descriptors.Classify(err)
	if kind != descriptors.NoLimit {
		c.mu.Lock()
		c.pressure = true
		c.mu.Unlock()
	}
	return kind
}

func (c *scriptedCapacity) refuse(class descriptors.Class) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.refused[class] = true
}

func (c *scriptedCapacity) free() {
	c.mu.Lock()
	defer c.mu.Unlock()
	clear(c.refused)
	c.pressure = false
	close(c.freed)
	c.freed = make(chan struct{})
}

func (c *scriptedCapacity) requestedClasses() map[descriptors.Class]bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[descriptors.Class]bool, len(c.requested))
	for class := range c.requested {
		out[class] = true
	}
	return out
}

// descriptorClasses is every class the controller declares.
func descriptorClasses() []descriptors.Class {
	var out []descriptors.Class
	for class := descriptors.Class(0); class.String() != "unknown"; class++ {
		out = append(out, class)
	}
	return out
}

type capacityRefusal struct {
	name string
	// class is refused by the budget; osErr is returned by the handle open.
	class descriptors.Class
	osErr error
}

// capacityRefusals is every refusal the controller can return for a handle:
// a budget refusal of each class and each OS limit Classify recognises.
func capacityRefusals() []capacityRefusal {
	var out []capacityRefusal
	for _, class := range descriptorClasses() {
		out = append(out, capacityRefusal{name: "budget-" + class.String(), class: class})
	}
	for _, errno := range []syscall.Errno{syscall.EMFILE, syscall.ENFILE} {
		if descriptors.Classify(errno) != descriptors.NoLimit {
			out = append(out, capacityRefusal{name: "os-" + errno.Error(), osErr: errno})
		}
	}
	return out
}

type capacityFixture struct {
	files    *credentialFiles
	capacity *scriptedCapacity
	root     string
	mu       sync.Mutex
	osErr    error
}

func newCapacityFixture(t *testing.T, secret string) *capacityFixture {
	t.Helper()
	fx := &capacityFixture{files: credentialFilesFixture(t), capacity: newScriptedCapacity()}
	fx.root = attachCredentialRoot(t, fx.files)
	testutil.FailErr(t, "seed credential", os.WriteFile(filepath.Join(fx.root, ".env"), []byte("TOKEN="+secret+"\n"), 0o600))
	idx := fx.files.index
	idx.register = noNativeCredentialRegistration
	idx.coverage = func(string) repochange.CredentialWatchCoverage {
		return repochange.CredentialWatchCoverage{Watching: true, Registered: true, Complete: true, Incarnation: 1}
	}
	idx.capacity = fx.capacity
	idx.walkFS.openAnchor = func(capacity anchorCapacity, path string) (*pinnedRootAnchor, error) {
		return pinRootAnchor(capacity, func(path string) (pinnedRootHandle, fs.FileInfo, error) {
			fx.mu.Lock()
			osErr := fx.osErr
			fx.mu.Unlock()
			if osErr != nil {
				return nil, nil, &os.PathError{Op: "open", Path: path, Err: osErr}
			}
			return openPinnedRootHandle(path)
		}, path)
	}
	t.Cleanup(func() { testutil.FailErr(t, "close index", fx.files.closeCredentialIndex(context.Background())) })
	return fx
}

func (fx *capacityFixture) apply(r capacityRefusal) {
	fx.mu.Lock()
	fx.osErr = r.osErr
	fx.mu.Unlock()
	if r.osErr == nil {
		fx.capacity.refuse(r.class)
	}
}

func (fx *capacityFixture) free() {
	fx.mu.Lock()
	fx.osErr = nil
	fx.mu.Unlock()
	fx.capacity.free()
}

// Every descriptor refusal on the path to a root's admission surfaces as
// retryable unavailable coverage, never as a storage or identity failure, and
// the root is rescheduled by itself once the capacity frees. A refusal of a
// class admission does not request never blocks it.
func TestCredentialCapacityRefusalsAreRetryableAndRecover(t *testing.T) {
	baseline := newCapacityFixture(t, "baseline-capacity-0000")
	testutil.FailErr(t, "baseline admission", awaitCredentials(t.Context(), baseline.files))
	gating := baseline.capacity.requestedClasses()
	if len(gating) == 0 {
		t.Fatal("admission requested no descriptor class")
	}

	for _, refusal := range capacityRefusals() {
		t.Run(refusal.name, func(t *testing.T) {
			secret := "capacity-" + refusal.name + "-7319"
			fx := newCapacityFixture(t, secret)
			fx.apply(refusal)

			err := awaitCredentials(t.Context(), fx.files)
			if refusal.osErr == nil && !gating[refusal.class] {
				testutil.FailErr(t, "admission under a refusal of an unrequested class", err)
				if !activeCredentialSecrets(fx.files, "proj-1")[secret] {
					t.Fatal("admission did not harvest the root")
				}
				return
			}
			var issue *projectroot.CoverageIssue
			if !errors.As(err, &issue) {
				t.Fatalf("refused admission = %v, want a coverage issue", err)
			}
			if issue.Reason != projectroot.CoverageReasonCoverageUnavailable || !issue.Retryable ||
				errors.Is(err, projectroot.ErrCoverageStorage) || errors.Is(err, errCredentialRootIdentityChanged) {
				t.Fatalf("refused admission = reason %q retryable %v (%v), want retryable coverage_unavailable", issue.Reason, issue.Retryable, err)
			}
			if current, err := fx.files.Current(t.Context(), "proj-1"); err != nil || current {
				t.Fatalf("refused root reported current = %v, %v", current, err)
			}

			fx.free()
			testutil.WaitFor(t, "refused root rescheduled once capacity freed", func() bool {
				current, err := fx.files.Current(t.Context(), "proj-1")
				return err == nil && current
			})
			if !activeCredentialSecrets(fx.files, "proj-1")[secret] {
				t.Fatal("recovered root was not harvested")
			}
			testutil.FailErr(t, "admission after recovery", awaitCredentials(t.Context(), fx.files))
		})
	}
}
