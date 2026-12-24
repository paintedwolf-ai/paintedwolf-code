package projectpaths

import (
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/pathreads"
)

// observeRead reports a path about to be read, with every link that leads to it.
func observeRead(observe func(pathreads.Kind, string), path string) {
	if observe == nil {
		return
	}
	target, err := prospectiveLinkTarget(path, func(link string) { observe(pathreads.Entry, link) })
	if err != nil {
		observe(pathreads.Unknown, path)
		return
	}
	observe(pathreads.Entry, target)
}

// observeOpened reports the names of a folder opened as a file, since its
// reader can list it through the descriptor.
func (p BoundPath) observeOpened(file *os.File) {
	if p.observe == nil {
		return
	}
	info, err := file.Stat()
	if err != nil {
		p.observe(pathreads.Unknown, p.Resolved.Abs)
		return
	}
	if !info.IsDir() {
		return
	}
	target, err := prospectiveLinkTarget(p.Resolved.Abs, func(string) {})
	if err != nil {
		p.observe(pathreads.Unknown, p.Resolved.Abs)
		return
	}
	p.observe(pathreads.Listing, target)
}

// observeChild reports one entry of the folder, whether or not the program goes
// on to open it: a search may skip a file for what an index says it holds.
func (d *BoundDir) observeChild(name string) {
	if d.dir.observe != nil {
		d.dir.observe(pathreads.Entry, d.physical+string(filepath.Separator)+name)
	}
}
