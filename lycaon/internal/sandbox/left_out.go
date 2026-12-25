package sandbox

import (
	"context"
	"path/filepath"
)

// LeftOutFiles are the files that searches and listings of one call pass over,
// because a person's path rule holds a read of them.
type LeftOutFiles interface {
	// Holds reports whether a rule holds the file at the absolute path.
	Holds(path string) bool
	// Leave is Holds, and records a held file as left out of the result.
	Leave(path string) bool
	// LeaveCommits records commits that a history passes over because they
	// change held files only.
	LeaveCommits(count int)
	// Key identifies the rules and approvals behind the answers.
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

// leaveOut adds the files a person's rules hold in projectDir to the profile's scope.
func (s CompiledReadScope) leaveOut(ctx context.Context, projectDir string) CompiledReadScope {
	files := LeftOutFilesFrom(ctx)
	if files == nil {
		return s
	}
	at := func(rel string) string { return filepath.Join(projectDir, filepath.FromSlash(rel)) }
	profile := s.Filter
	s.Profile = profile
	s.Held = func(rel string) bool { return rel != "." && files.Holds(at(rel)) }
	s.Filter = func(rel string, isDir bool) bool {
		return (profile == nil || profile(rel, isDir)) && (rel == "." || !files.Leave(at(rel)))
	}
	s.Key += ":" + files.Key()
	return s
}
