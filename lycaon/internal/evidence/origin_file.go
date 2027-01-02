package evidence

import (
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/projectroot"
)

// OriginFile names a file or folder by the folder that holds it, so that a worker
// and its chat mean the same file wherever each of them works. The zero value
// names nothing.
type OriginFile struct {
	rootID string
	path   string
	// A session's scratch and output folders are its own. Another session finds
	// what is in them by its absolute path.
	session string
	abs     string
}

// FileInRoot names a path inside an attached folder. rootID is empty for a session
// that has no attached folder.
func FileInRoot(rootID, rel string) OriginFile {
	rel = NormalizeLedgerPath(rel)
	if rel == "" {
		return OriginFile{}
	}
	return OriginFile{rootID: rootID, path: rel}
}

// FileOutside names a file by its absolute path.
func FileOutside(abs string) OriginFile {
	return OriginFile{path: filepath.ToSlash(filepath.Clean(abs))}
}

// FileInSession names a file in a session's own folders by its @scratch or @output
// address, and by its absolute path where that is known.
func FileInSession(sessionID, address, abs string) OriginFile {
	if area, rel, ok := projectroot.SessionAddress(address); ok {
		address = sessionFileAddress(area, rel)
	}
	return OriginFile{path: NormalizeLedgerPath(address), session: sessionID, abs: filepath.ToSlash(abs)}
}

func sessionFileAddress(area, rel string) string { return path.Join("@"+area, rel) }

// AreaPath is the absolute path of an @scratch or @output address, or "" where the
// folder is not known.
func AreaPath(areas projectroot.SessionAreas, address string) string {
	area, rel, ok := projectroot.SessionAddress(address)
	if !ok || areas.Dir(area) == "" {
		return ""
	}
	abs, err := projectroot.SessionPath(areas.Dir(area), rel)
	if err != nil {
		return ""
	}
	return abs
}

// OriginFile names the file that token means to the session with these folders.
func (r CitationRoots) OriginFile(sessionID, token string) OriginFile {
	if _, _, area := projectroot.SessionAddress(token); area {
		return FileInSession(sessionID, token, "")
	}
	if address, ok := r.Areas.DisplayAbs(token, "@"); ok {
		return FileInSession(sessionID, address, token)
	}
	id := custodyIdentity(r, token)
	return OriginFile{rootID: id.RootID, path: id.ScopeRel}
}

// OriginFiles names the files that rec, a record of the session with these areas, is about.
func (rec Record) OriginFiles(sessionID string, areas projectroot.SessionAreas) []OriginFile {
	var files []OriginFile
	for _, p := range IndexedPathsForRecord(rec) {
		for _, rootID := range rec.pathRootIDs(p) {
			if _, _, area := projectroot.SessionAddress(p); area && rootID == "" {
				files = append(files, FileInSession(sessionID, p, AreaPath(areas, p)))
				continue
			}
			files = append(files, OriginFile{rootID: rootID, path: p})
		}
	}
	return files
}

// Named reports whether f names a file.
func (f OriginFile) Named() bool { return f.path != "" }

// String is f for a message.
func (f OriginFile) String() string { return f.path }

// RootID is the attached folder that holds f, if one does.
func (f OriginFile) RootID() string { return f.rootID }

// InSessionArea reports whether f lies in a session's own scratch or output folder.
func (f OriginFile) InSessionArea() bool {
	if f.rootID != "" {
		return false
	}
	_, _, ok := projectroot.SessionAddress(f.path)
	return ok
}

// AreaPath is the absolute path of a file in a session's own folders.
func (f OriginFile) AreaPath() string { return f.abs }

// Unplaced reports whether f is a relative path of which nothing says where it starts.
func (f OriginFile) Unplaced() bool {
	return f.path != "" && f.rootID == "" && f.session == "" && !strings.HasPrefix(f.path, "/") && !isWindowsDriveKey(f.path)
}

// UnplacedFile is a file of p that is Unplaced, if there is one.
func (p ProgramHTTPProvenance) UnplacedFile() OriginFile {
	for _, origin := range p.Origins {
		if origin.File.Unplaced() {
			return origin.File
		}
	}
	for _, announced := range p.AnnouncedFiles {
		if announced.File.Unplaced() {
			return announced.File
		}
	}
	return OriginFile{}
}

// Folder is the folder that holds f. The top of a folder that OriginFile starts
// from has none.
func (f OriginFile) Folder() OriginFile {
	var above string
	switch {
	case f.path == "":
	case f.rootID == "":
		above = FolderOfKey(f.path)
	case f.path != ".":
		above = path.Dir(f.path)
	}
	if above == "" {
		return OriginFile{}
	}
	f.path = above
	if f.abs != "" {
		f.abs = path.Dir(f.abs)
	}
	return f
}

// PathIn is the path of f inside folder.
func (f OriginFile) PathIn(folder OriginFile) (string, bool) {
	if f.rootID != folder.rootID || f.session != folder.session || f.path == folder.path {
		return "", false
	}
	if f.rootID != "" && folder.path == "." {
		return f.path, f.path != ""
	}
	return KeyInFolder(folder.path, f.path)
}

// Join is the file at rel inside the folder f.
func (f OriginFile) Join(rel string) OriginFile {
	f.path = path.Join(f.path, rel)
	if f.abs != "" {
		f.abs = path.Join(f.abs, rel)
	}
	return f
}

// identityFor is what sessionID records f as.
func (f OriginFile) identityFor(sessionID string) PathIdentity {
	if f.session == "" || f.session == sessionID {
		return PathIdentity{RootID: f.rootID, ScopeRel: f.path}
	}
	if f.abs != "" {
		return PathIdentity{ScopeRel: f.abs}
	}
	return PathIdentity{ScopeRel: "@" + f.session + "/" + strings.TrimPrefix(f.path, "@")}
}

// key is the ledger key of f for sessionID, whose folders r names.
func (r CitationRoots) key(sessionID string, f OriginFile) string {
	return r.identityKey(f.identityFor(sessionID))
}

// identityKey spells id as the session with these folders does. A file in a folder
// that the session does not have keeps the folder's ID, so that no file of the
// session has the same key.
func (r CitationRoots) identityKey(id PathIdentity) string {
	switch {
	case id.RootID == "":
		if address, ok := r.Areas.DisplayAbs(id.ScopeRel, "@"); ok {
			return address
		}
		return id.ScopeRel
	case !slices.ContainsFunc(r.Roots, func(root projectroot.RootRef) bool { return root.ID == id.RootID }):
		return "@" + id.RootID + "/" + id.ScopeRel
	}
	return NormalizeLedgerPath(projectroot.DisplayPath(r.Roots, r.ActiveRootID, id.RootID, id.ScopeRel))
}

// StampCustodyKeys gives every path of rec the key that its OriginFile has, also in
// a folder that the session no longer has.
func StampCustodyKeys(roots CitationRoots, rec *Record) {
	for _, p := range IndexedPathsForRecord(*rec) {
		for _, rootID := range rec.pathRootIDs(p) {
			id := PathIdentity{RootID: rootID, ScopeRel: p}
			key := roots.identityKey(id)
			if key == p {
				continue
			}
			if rec.paths.display == nil {
				rec.paths.display = map[PathIdentity]string{}
			}
			rec.paths.display[id] = key
		}
	}
}
