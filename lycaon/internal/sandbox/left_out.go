package sandbox

import (
	"context"
	"path/filepath"
)

// LeftOutFiles are the files whose content the walks of one call pass over,
// because reading one takes an answer of its own.
type LeftOutFiles interface {
	// NamesOnly reports a call that shows no content. Its walks show every
	// name, and only stay out of the folders that Leave names.
	NamesOnly() bool
	// Holds reports whether the file at the absolute path stays out.
	Holds(path string) bool
	// Leave is Holds, and records a held file as left out of the result.
	Leave(path string) bool
	// CopyLacks reports whether the call left something out of the copy it
	// made, and records that the copy lacks it.
	CopyLacks() bool
	// Key identifies the approvals behind the answers.
	Key() string
}

type leftOutFilesKey struct{}

// WithLeftOutFiles sets what the reads under ctx leave out; nil leaves out none.
func WithLeftOutFiles(ctx context.Context, files LeftOutFiles) context.Context {
	return context.WithValue(ctx, leftOutFilesKey{}, files)
}

// LeftOutFilesFrom returns what the reads under ctx leave out, or nil.
func LeftOutFilesFrom(ctx context.Context) LeftOutFiles {
	files, _ := ctx.Value(leftOutFilesKey{}).(LeftOutFiles)
	return files
}

// leaveOut takes what the call leaves out of projectDir from the profile's scope.
func (s CompiledReadScope) leaveOut(ctx context.Context, projectDir string) CompiledReadScope {
	files := LeftOutFilesFrom(ctx)
	if files == nil || files.NamesOnly() {
		return s
	}
	at := func(rel string) string { return filepath.Join(projectDir, filepath.FromSlash(rel)) }
	profile := s.Profile
	s.Held = func(rel string) bool { return rel != "." && files.Holds(at(rel)) }
	s.Filter = func(rel string, isDir bool) bool {
		return (profile == nil || profile(rel, isDir)) && (rel == "." || !files.Leave(at(rel)))
	}
	s.Key += ":" + files.Key()
	return s
}
