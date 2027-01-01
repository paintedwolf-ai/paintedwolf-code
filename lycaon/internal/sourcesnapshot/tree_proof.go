package sourcesnapshot

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/sourcescope"
)

// treeProof collects, during one survey, whether nothing it looked at changed
// since before the survey began. If so, the survey is the tree at that moment.
type treeProof struct {
	floor fspath.TreeFloor
	// missing says what kept the survey from being a proof.
	missing proofGap
}

type proofGap string

const (
	proofGapNone     proofGap = ""
	proofGapChanged  proofGap = "changed"
	proofGapClock    proofGap = "clock"
	proofGapUnread   proofGap = "unread"
	proofGapNotAsked proofGap = "not_asked"
)

func takeTreeProof(root string) *treeProof {
	return &treeProof{floor: fspath.TakeTreeFloor(root)}
}

func (p *treeProof) fail(gap proofGap) {
	if p.missing == proofGapNone {
		p.missing = gap
	}
}

func (p *treeProof) saw(seen fspath.FileObservation) {
	if !p.floor.Settles(seen) {
		p.fail(proofGapChanged)
	}
}

// folderDone looks at a folder after everything in it was visited, and at the
// ignore files that decided what was. A new one would have changed the folder.
func (p *treeProof) folderDone(rel, abs string) {
	if p.missing != proofGapNone {
		return
	}
	look := os.Lstat
	settles := p.floor.Settles
	if rel == "." {
		// The root may be named through a link.
		look, settles = os.Stat, p.floor.SettlesRoot
	}
	info, err := look(abs)
	if err != nil {
		p.fail(proofGapUnread)
		return
	}
	if !settles(fspath.ObserveFile(info)) {
		p.fail(proofGapChanged)
		return
	}
	for _, name := range sourcescope.IgnoreFilesOf(rel) {
		path := filepath.Join(abs, name)
		info, err := os.Lstat(path)
		if absent(err) && filepath.Dir(path) != abs {
			// The folder that would hold it was not part of the walk.
			info, err = os.Lstat(filepath.Dir(path))
		}
		switch {
		case err == nil:
			p.saw(fspath.ObserveFile(info))
		case !absent(err):
			p.fail(proofGapUnread)
		}
	}
}

func absent(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

// complete ends the collection.
func (p *treeProof) complete() bool {
	if !p.floor.ClockHeld() {
		p.fail(proofGapClock)
	}
	return p.missing == proofGapNone
}
