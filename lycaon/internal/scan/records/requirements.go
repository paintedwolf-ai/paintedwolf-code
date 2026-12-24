package records

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/scan/lockfile"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/pkg/api"
)

// maxCurrentFile bounds one file read to compare a finding with today's bytes.
const maxCurrentFile = 64 << 20

var errFileTooLarge = errors.New("file is over the comparison limit")

// scannedDigests looks up each file of one scan's source revision once.
func (p *Provider) scannedDigests(ctx context.Context, scope RootScope, s api.CodeScan) func(path string) string {
	known := map[string]string{}
	return func(path string) string {
		if p.ScannedDigest == nil || path == "" || s.SourceSnapshotID == "" {
			return ""
		}
		digest, ok := known[path]
		if !ok {
			digest = p.ScannedDigest(ctx, s.SourceSnapshotID, scope.CanonicalPath, path)
			known[path] = digest
		}
		return digest
	}
}

func findingPackage(f api.SecurityFinding) api.AdvisoryPackageRef {
	if f.Properties == nil || f.Properties.Lycaon == nil || f.Properties.Lycaon.Advisory == nil || f.Properties.Lycaon.Advisory.Package == nil {
		return api.AdvisoryPackageRef{}
	}
	return *f.Properties.Lycaon.Advisory.Package
}

type currentFile struct {
	text   []byte
	digest string
	err    error
}

// currentFiles reads the files findings name as they are now, each once per
// read and never outside the root.
type currentFiles struct {
	root  *os.Root
	err   error
	files map[string]currentFile
}

func newCurrentFiles(dir string) *currentFiles {
	root, err := os.OpenRoot(dir)
	return &currentFiles{root: root, err: err, files: map[string]currentFile{}}
}

func (c *currentFiles) close() {
	if c.root != nil {
		_ = c.root.Close()
	}
}

func (c *currentFiles) read(path string) currentFile {
	if c.err != nil {
		return currentFile{err: c.err}
	}
	if got, ok := c.files[path]; ok {
		return got
	}
	var got currentFile
	file, err := c.root.Open(filepath.FromSlash(path))
	if err == nil {
		got.text, err = io.ReadAll(io.LimitReader(file, maxCurrentFile+1))
		err = errors.Join(err, file.Close())
	}
	if err == nil && len(got.text) > maxCurrentFile {
		got.text, err = nil, errFileTooLarge
	}
	got.err = err
	if err == nil {
		got.digest = textfile.StringSHA256(string(got.text))
	}
	c.files[path] = got
	return got
}

// current reports whether path still has the scanned bytes, or nil when either
// side is unknown. A file that is gone no longer has them.
func (c *currentFiles) current(path, scanned string) *int64 {
	if scanned == "" {
		return nil
	}
	file := c.read(path)
	var same int64
	switch {
	case errors.Is(file.err, fs.ErrNotExist):
	case file.err != nil:
		return nil
	case file.digest == scanned:
		same = 1
	}
	return &same
}

// readFindingRequirements follows a finding's package back to the project's
// own requirements, in the lock file it was found in. A lock file that changed
// since the scan answers for other bytes and gives no rows.
func (p *Provider) readFindingRequirements(ctx context.Context, scope RootScope, cache *statementScopeCache, req recordrelations.Request) ([]recordrelations.FindingRequirementsRow, []recordrelations.Incomplete, error) {
	visible, err := scope.inventory(ctx)
	if err != nil {
		return nil, nil, err
	}
	scans, incomplete, err := p.completeScans(ctx, scope, visible, cache, req)
	if err != nil {
		return nil, nil, err
	}
	files := newCurrentFiles(scope.CanonicalPath)
	defer files.close()
	graphs := map[string]*lockfile.Graph{}
	unread := map[string]bool{}
	var rows []recordrelations.FindingRequirementsRow
	for _, s := range scans {
		digests := p.scannedDigests(ctx, scope, s)
		for _, f := range s.Findings {
			pkg := findingPackage(f)
			if pkg.Name == "" || len(f.Locations) == 0 || !lockfile.Reads(f.Locations[0].URI) {
				continue
			}
			path := f.Locations[0].URI
			current := files.current(path, digests(path))
			if current == nil {
				unread[path] = true
				continue
			}
			if *current == 0 || unread[path] {
				continue
			}
			graph := graphs[path]
			if graph == nil {
				if graph, err = lockfile.Parse(path, files.read(path).text); err != nil {
					unread[path] = true
					continue
				}
				graphs[path] = graph
			}
			requirements, locked := graph.BroughtInBy(lockfile.Package{Name: pkg.Name, Version: pkg.Version})
			if !locked {
				unread[path] = true
				continue
			}
			for _, r := range requirements {
				rows = append(rows, recordrelations.FindingRequirementsRow{ScanId: s.ID, Fingerprint: f.Fingerprints.Primary, Requirement: r.Name, Version: r.Version})
			}
		}
	}
	for _, path := range slices.Sorted(maps.Keys(unread)) {
		incomplete = append(incomplete, recordrelations.Incomplete{Reason: recordrelations.ReasonFileUnread, Subject: path, Count: 1})
	}
	return rows, incomplete, nil
}
