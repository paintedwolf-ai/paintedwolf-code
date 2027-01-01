package repochange

import (
	"bytes"
	"path/filepath"
	"strings"
	"sync"
)

// checkoutPosition is the branch and the commit a checkout stands on, with the
// log of its moves. The zero value is a position that could not be read.
type checkoutPosition struct {
	head, commit string
	log          fileDigest
}

// lastPosition is the position a root's observers were last told about.
type lastPosition struct {
	mu   sync.Mutex
	told checkoutPosition
}

// note makes now the position told and reports whether the checkout moved since
// the one before. A position that is not known counts as moved.
func (l *lastPosition) note(now checkoutPosition) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	moved := now == (checkoutPosition{}) || now != l.told
	l.told = now
	return moved
}

func (s refSurfaces) position(readFile func(string) ([]byte, error)) checkoutPosition {
	if s.gitDir == "" {
		return checkoutPosition{}
	}
	read := func(path string) (raw []byte, ok bool) {
		raw, err := readFile(path)
		return raw, err == nil || absent(err)
	}
	head, _ := read(filepath.Join(s.gitDir, "HEAD"))
	log, ok := read(filepath.Join(s.logs(), "HEAD"))
	at := checkoutPosition{head: string(bytes.TrimSpace(head)), log: digestOf(log)}
	at.commit = at.head
	if name, symbolic := strings.CutPrefix(at.head, "ref:"); symbolic && ok {
		name = strings.TrimSpace(name)
		if !strings.HasPrefix(name, "refs/heads/") || !filepath.IsLocal(name) {
			return checkoutPosition{}
		}
		var ref []byte
		if ref, ok = read(filepath.Join(s.commonDir, filepath.FromSlash(name))); ok && len(ref) == 0 {
			var packed []byte
			packed, ok = read(filepath.Join(s.commonDir, "packed-refs"))
			ref = packedRef(packed, name)
		}
		at.commit = string(bytes.TrimSpace(ref))
	}
	// A branch without a commit, or refs kept in another format, tell nothing.
	if !ok || at.commit == "" {
		return checkoutPosition{}
	}
	return at
}

func packedRef(packed []byte, name string) []byte {
	for line := range bytes.Lines(packed) {
		if commit, ref, ok := bytes.Cut(bytes.TrimSpace(line), []byte(" ")); ok && string(ref) == name {
			return commit
		}
	}
	return nil
}
