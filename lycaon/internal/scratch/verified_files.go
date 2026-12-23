package scratch

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"slices"
	"sync"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
)

const (
	maxVerifiedSessions        = 64
	maxVerifiedFilesPerSession = 256
)

// StoredFile is a read-only file the host wrote, and the content it must hold.
type StoredFile struct {
	SessionID string
	OutputDir string
	Rel       string
	// Content names the stored bytes.
	Content string
	Size    int64
	// Matches reports whether a SHA-256 digest in hex is the stored one.
	Matches func(digest string) bool
}

// VerifiedFiles remembers which stored files were read and found intact, so an
// unchanged file is not read again. It keeps a bounded number of sessions and
// of files in each.
type VerifiedFiles struct {
	mu       sync.Mutex
	sessions map[string]*verifiedSession
	order    []string
}

type verifiedSession struct {
	files map[string]verifiedFile
	order []string
}

type verifiedFile struct {
	content string
	parent  string
	seen    fspath.FileObservation
}

func NewVerifiedFiles() *VerifiedFiles {
	return &VerifiedFiles{sessions: map[string]*verifiedSession{}}
}

// Intact reports whether the file is a regular read-only file with the stored
// content, reached without following a link. reread reads it even when nothing
// changed since the last time.
func (v *VerifiedFiles) Intact(file StoredFile, reread bool) bool {
	root, err := fseffect.OpenReadRoot(file.OutputDir)
	if err != nil {
		return false
	}
	defer func() { _ = root.Close() }()
	opened, parent, err := root.OpenCanonicalFile(file.Rel)
	if err != nil {
		return false
	}
	defer func() { _ = opened.Close() }()
	info, err := opened.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o444 || info.Size() != file.Size {
		return false
	}
	now := verifiedFile{content: file.Content, parent: parent, seen: fspath.ObserveFile(info)}
	if !reread && now.seen.Known && v.remembers(file, now) {
		return true
	}
	digest, err := fileDigest(opened)
	if err != nil || !file.Matches(digest) {
		return false
	}
	if now.seen.Known {
		v.remember(file, now)
	}
	return true
}

func fileDigest(file *os.File) (string, error) {
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func (v *VerifiedFiles) remembers(file StoredFile, now verifiedFile) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	session := v.sessions[file.SessionID]
	return session != nil && session.files[file.Rel] == now
}

func (v *VerifiedFiles) remember(file StoredFile, now verifiedFile) {
	v.mu.Lock()
	defer v.mu.Unlock()
	session := v.sessions[file.SessionID]
	if session == nil {
		if len(v.order) >= maxVerifiedSessions {
			delete(v.sessions, v.order[0])
			v.order = v.order[1:]
		}
		session = &verifiedSession{files: map[string]verifiedFile{}}
		v.sessions[file.SessionID] = session
		v.order = append(v.order, file.SessionID)
	}
	if _, known := session.files[file.Rel]; !known {
		if len(session.order) >= maxVerifiedFilesPerSession {
			delete(session.files, session.order[0])
			session.order = session.order[1:]
		}
		session.order = append(session.order, file.Rel)
	}
	session.files[file.Rel] = now
}

// Forget drops what is known about one file. A file just written is read once
// before it is trusted.
func (v *VerifiedFiles) Forget(sessionID, rel string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	session := v.sessions[sessionID]
	if session == nil {
		return
	}
	delete(session.files, rel)
	session.order = slices.DeleteFunc(session.order, func(name string) bool { return name == rel })
}

func (v *VerifiedFiles) ForgetSession(sessionID string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	delete(v.sessions, sessionID)
	v.order = slices.DeleteFunc(v.order, func(name string) bool { return name == sessionID })
}
