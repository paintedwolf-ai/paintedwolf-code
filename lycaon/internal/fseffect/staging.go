package fseffect

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/fspath"
)

// Replace stages and conditional Remove quarantines beside the destination,
// where a directory listing or watcher can see the entry. The registry holds
// each such entry by name and its held parent's identity from before it exists
// until stagingRetention after it is gone, so observers that list or report
// late can withhold exactly the entries this process created.
const stagingRetention = 2 * time.Second

// StagedName returns a new hidden name for content that is staged for target or
// moved out of its way.
func StagedName(target string) string {
	var nonce [stagedNonceBytes]byte
	_, _ = rand.Read(nonce[:]) // It never fails.
	return "." + stagedStem(target) + "." + hex.EncodeToString(nonce[:]) + stagedSuffix
}

// StagedNamePattern matches every StagedName of target. literal turns a name
// into a pattern.
func StagedNamePattern(target string, literal func(string) string) string {
	return literal("."+stagedStem(target)+".") + "[0-9a-f]+" + literal(stagedSuffix)
}

const (
	stagedNonceBytes = 12
	stagedSuffix     = ".tmp"
	maxNameBytes     = 255
)

// stagedStem shortens a name that would leave no room for the rest.
func stagedStem(target string) string {
	room := maxNameBytes - len("..") - 2*stagedNonceBytes - len(stagedSuffix)
	if len(target) <= room {
		return target
	}
	for !utf8.RuneStart(target[room]) {
		room--
	}
	return target[:room]
}

type stagingEntry struct {
	directory string
	retired   time.Time
}

var staging = struct {
	sync.RWMutex
	byName map[string][]*stagingEntry
	// retired lists holds in retirement order for pruning.
	retired []stagingHold
}{byName: map[string][]*stagingEntry{}}

// stagingHold covers one entry name the door is about to create.
type stagingHold struct {
	name  string
	entry *stagingEntry
	notes *stagedNotes
	note  uint64
}

// holdStaging hides an entry from observers and notes it for the next start. It
// comes before the entry exists. aside marks content that is moved out of the
// way, not written.
func holdStaging(folder, identity, name, target string, aside bool) (stagingHold, error) {
	hold := stagingHold{name: name, entry: &stagingEntry{directory: identity}}
	staging.Lock()
	staging.byName[name] = append(staging.byName[name], hold.entry)
	staging.Unlock()
	if notes := currentNotes(); notes != nil && notes.covers(folder) {
		id, err := notes.begin(stagedNote{Folder: folder, FolderID: identity, Name: name, Target: target, Aside: aside})
		if err != nil {
			hold.abandon()
			return stagingHold{}, fmt.Errorf("note staged file: %w", err)
		}
		hold.notes, hold.note = notes, id
	}
	return hold, nil
}

// exchanging notes the written file before it changes places with the target.
func (h stagingHold) exchanging(ours writtenFile) error {
	if h.notes == nil {
		return nil
	}
	return h.notes.exchanging(h.note, ours)
}

func (h stagingHold) notExchanged() error {
	if h.notes == nil {
		return nil
	}
	return h.notes.notExchanged(h.note)
}

func (h stagingHold) end() {
	if h.notes != nil {
		h.notes.done(h.note)
	}
}

// Staged is an entry that a promotion stages itself.
type Staged struct{ hold stagingHold }

// HoldStaged covers name, which will be staged in dir for target, as this door
// covers its own.
func HoldStaged(dir, name, target string) (Staged, error) {
	identity, err := fspath.EntryIdentity(dir + string(os.PathSeparator) + ".")
	if err != nil {
		return Staged{}, err
	}
	hold, err := holdStaging(dir, identity, name, target, false)
	return Staged{hold: hold}, err
}

// Retire ends the cover once the entry is gone.
func (s Staged) Retire() { s.hold.retire() }

// abandon drops a hold whose name the door never created.
func (h stagingHold) abandon() {
	h.end()
	staging.Lock()
	defer staging.Unlock()
	dropStagingLocked(h.name, h.entry)
}

// retire starts the retention window once the entry no longer exists.
func (h stagingHold) retire() {
	h.end()
	now := time.Now()
	staging.Lock()
	defer staging.Unlock()
	h.entry.retired = now
	expired := 0
	for _, old := range staging.retired {
		if now.Sub(old.entry.retired) <= stagingRetention {
			break
		}
		dropStagingLocked(old.name, old.entry)
		expired++
	}
	staging.retired = append(staging.retired[expired:], h)
}

func dropStagingLocked(name string, drop *stagingEntry) {
	entries := staging.byName[name]
	for i, entry := range entries {
		if entry == drop {
			entries = append(entries[:i], entries[i+1:]...)
			break
		}
	}
	if len(entries) == 0 {
		delete(staging.byName, name)
		return
	}
	staging.byName[name] = entries
}

// IsStaging reports whether name inside dir is, or within the retention window
// was, a replacement or removal entry this process created. It matches the
// directory by filesystem identity, so a same-named file anywhere else and any
// entry the door did not create are never reported.
func IsStaging(dir, name string) bool {
	staged, _ := IsStagingAt(name, func() (string, error) {
		// The trailing "." identifies the directory rather than a link to it.
		return fspath.EntryIdentity(dir + string(os.PathSeparator) + ".")
	})
	return staged
}

// IsStagingAt checks an entry against the held identity of its parent.
// Resolve the parent only for names currently covered by a hold.
func IsStagingAt(name string, parentIdentity func() (string, error)) (bool, error) {
	now := time.Now()
	staging.RLock()
	var directories []string
	for _, entry := range staging.byName[name] {
		if entry.retired.IsZero() || now.Sub(entry.retired) <= stagingRetention {
			directories = append(directories, entry.directory)
		}
	}
	staging.RUnlock()
	if len(directories) == 0 {
		return false, nil
	}
	identity, err := parentIdentity()
	if err != nil {
		return false, err
	}
	for _, directory := range directories {
		if directory == identity {
			return true, nil
		}
	}
	return false, nil
}
