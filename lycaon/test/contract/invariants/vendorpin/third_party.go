package vendorpin

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/paintedwolf-ai/snib"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

const (
	thirdPartyDir    = "third_party"
	thirdPartyLedger = thirdPartyDir + "/provenance.yaml"
)

type thirdPartyRelease struct {
	Upstream string `yaml:"upstream"`
	Ref      string `yaml:"ref"`
	Commit   string `yaml:"commit"`
}

// thirdPartyCopy is the ledger entry of one folder below third_party.
type thirdPartyCopy struct {
	ID                string `yaml:"id"`
	thirdPartyRelease `yaml:",inline"`
	// TreeSHA256 digests the files the folder keeps, as the release ships them.
	TreeSHA256 string `yaml:"tree_sha256"`
	// Patches lead from the release to the folder, in the order they apply.
	Patches []string `yaml:"patches"`
	// Also names a second release that some of the folder's files come from.
	Also []struct {
		thirdPartyRelease `yaml:",inline"`
		Files             []string `yaml:"files"`
	} `yaml:"also"`
	// Pins names the folder's own pin file. It replaces every field but ID.
	Pins string `yaml:"pins"`

	site snib.InputSite
}

func (c thirdPartyCopy) dir() string { return thirdPartyDir + "/" + c.ID }

func thirdPartyCopies(r *invariants.Run) []thirdPartyCopy {
	return invariants.FamilyPart(r.Corpus, thirdPartyLedger, func() ([]thirdPartyCopy, error) {
		var ledger struct {
			Vendors []thirdPartyCopy `yaml:"vendors"`
		}
		rows := vendorSites(r, thirdPartyLedger, &ledger)
		for i := range ledger.Vendors {
			ledger.Vendors[i].site = snib.InputSite{File: thirdPartyLedger, Line: rows[i].Line, Key: ledger.Vendors[i].ID}
		}
		return ledger.Vendors, nil
	})
}

func reportThirdParty(r *invariants.Run, site snib.InputSite, format string, args ...any) {
	r.ReportInput(site, invariants.ID{Call: "check", Finding: "violation", Key: site.Key}, format, args...)
}

// The folders and patches come from the disk, so a new one cannot be forgotten.
func thirdPartyCopiesAreRecorded(r *invariants.Run) {
	entries, err := os.ReadDir(r.Path(thirdPartyDir))
	r.Must(err)
	unrecorded := map[string]bool{}
	for _, e := range entries {
		if e.IsDir() || strings.HasSuffix(e.Name(), ".patch") {
			unrecorded[e.Name()] = true
		}
	}
	take := func(c thirdPartyCopy, name, what string) {
		if !unrecorded[name] {
			reportThirdParty(r, c.site, "%s: %s %s/%s is missing or recorded twice", c.ID, what, thirdPartyDir, name)
		}
		delete(unrecorded, name)
	}
	for _, c := range thirdPartyCopies(r) {
		take(c, c.ID, "folder")
		for _, patch := range c.Patches {
			take(c, patch, "patch")
		}
		if c.Pins != "" {
			continue
		}
		pinned(r, c.site, c.Commit, c.TreeSHA256, c.Upstream, "the comparison in "+thirdPartyDir+"/README.md")
		if c.Ref == "" {
			reportThirdParty(r, c.site, "%s: no ref names the release", c.ID)
		}
		for _, also := range c.Also {
			if !commitSHA.MatchString(also.Commit) || !strings.HasPrefix(also.Upstream, "https://") || also.Ref == "" || len(also.Files) == 0 {
				reportThirdParty(r, c.site, "%s: a release under also needs upstream, ref, commit and files", c.ID)
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(unrecorded)) {
		site := snib.InputSite{File: thirdPartyDir + "/" + name, Key: name}
		reportThirdParty(r, site, "%s has no entry in %s", site.File, thirdPartyLedger)
	}
}

func thirdPartyCopiesAreReleasePlusPatch(r *invariants.Run) {
	for _, c := range thirdPartyCopies(r) {
		if _, err := os.Stat(r.Path(c.dir())); errors.Is(err, fs.ErrNotExist) {
			continue // third-party-copies-are-recorded reports it.
		}
		files, err := plainFiles(r, c.dir())
		if err == nil && c.Pins != "" {
			err = matchPins(r, c, files)
		} else if err == nil {
			err = matchRelease(r, c, files)
		}
		if err != nil {
			reportThirdParty(r, c.site, "%s: %v", c.dir(), err)
		}
	}
}

// plainFiles maps every file below dir, relative to it, to its SHA-256. The digest
// of a tree covers names and bytes only, so links and executables are refused here:
// module releases carry neither.
func plainFiles(r *invariants.Run, dir string) (map[string]string, error) {
	sums := map[string]string{}
	for _, e := range r.Entries(dir) {
		if e.Mode.IsDir() {
			continue
		}
		info, err := os.Lstat(r.Path(e.Rel))
		r.Must(err)
		if !info.Mode().IsRegular() || info.Mode().Perm()&0o111 != 0 {
			return nil, fmt.Errorf("%s is a link, a special file or executable", e.Rel)
		}
		sum, err := fileSHA256(r.Path(e.Rel))
		r.Must(err)
		sums[strings.TrimPrefix(e.Rel, dir+"/")] = sum
	}
	return sums, nil
}

func matchRelease(r *invariants.Run, c thirdPartyCopy, sums map[string]string) error {
	work, err := os.MkdirTemp(r.Scratch(), "third-party-")
	r.Must(err)
	touched := map[string]bool{}
	for _, patch := range slices.Backward(c.Patches) {
		patch = r.Path(thirdPartyDir + "/" + patch)
		stat, err := gitApply(work, "--numstat", patch)
		if err != nil {
			return err
		}
		for line := range strings.Lines(stat) {
			// Added lines, removed lines, name.
			columns := strings.SplitN(strings.TrimSuffix(line, "\n"), "\t", 3)
			if len(columns) != 3 {
				return fmt.Errorf("unexpected git apply --numstat line %q", line)
			}
			name := columns[2]
			if _, held := sums[name]; !held || touched[name] {
				continue // A file the patch removes, or one an earlier step already copied.
			}
			touched[name] = true
			data, err := os.ReadFile(r.Path(c.dir() + "/" + name))
			r.Must(err)
			target := filepath.Join(work, filepath.FromSlash(name))
			r.Must(os.MkdirAll(filepath.Dir(target), 0o755))
			r.Must(os.WriteFile(target, data, 0o644))
		}
		if _, err := gitApply(work, "--reverse", patch); err != nil {
			return err
		}
	}
	for name := range touched {
		delete(sums, name)
	}
	r.Must(filepath.WalkDir(work, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		name, err := filepath.Rel(work, path)
		if err != nil {
			return err
		}
		sums[filepath.ToSlash(name)], err = fileSHA256(path)
		return err
	}))
	if got := treeDigest(sums); got != c.TreeSHA256 {
		return fmt.Errorf("without %v the files have digest %s, but %s %s has %s; write the change into the patch (%s/README.md) or undo it",
			c.Patches, got, c.Upstream, c.Ref, c.TreeSHA256, thirdPartyDir)
	}
	return nil
}

// treeDigest is tree_digest of scripts/vendor-scan-rules.sh.
func treeDigest(sums map[string]string) string {
	digest := sha256.New()
	for _, name := range slices.Sorted(maps.Keys(sums)) {
		fmt.Fprintf(digest, "%s  ./%s\n", sums[name], name)
	}
	return hex.EncodeToString(digest.Sum(nil))
}

// gitApply runs git apply in dir as if no repository were around it.
func gitApply(dir, mode, patch string) (string, error) {
	cmd := exec.CommandContext(context.Background(), "git", "apply", mode, "--unidiff-zero", "--whitespace=nowarn", patch)
	cmd.Dir = dir
	cmd.Env = append(slices.DeleteFunc(os.Environ(), func(kv string) bool { return strings.HasPrefix(kv, "GIT_") }),
		"GIT_CEILING_DIRECTORIES="+filepath.Dir(dir))
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git apply %s %s: %w: %s", mode, filepath.Base(patch), err, strings.TrimSpace(stderr.String()))
	}
	return string(out), nil
}

// matchPins compares the folder with third_party/mlx/pin.json, which the offline
// MLX build reads too.
func matchPins(r *invariants.Run, c thirdPartyCopy, sums map[string]string) error {
	type patch struct {
		File   string `json:"file"`
		SHA256 string `json:"sha256"`
	}
	var pin struct {
		Sources []struct {
			Archive string `json:"archive"`
			SHA256  string `json:"sha256"`
			Patch   patch  `json:"patch"`
		} `json:"sources"`
		Crate struct {
			Patch patch `json:"patch"`
		} `json:"mlx_sys_crate"`
	}
	r.Must(json.Unmarshal(r.Bytes(c.dir()+"/"+c.Pins), &pin))
	want := map[string]string{c.Pins: sums[c.Pins]}
	for _, source := range pin.Sources {
		want[source.Archive] = source.SHA256
		if source.Patch.File != "" {
			want[source.Patch.File] = source.Patch.SHA256
		}
	}
	if pin.Crate.Patch.File != "" {
		want[pin.Crate.Patch.File] = pin.Crate.Patch.SHA256
	}
	var wrong []string
	for name := range want {
		if sums[name] != want[name] {
			wrong = append(wrong, name)
		}
	}
	for name := range sums {
		if _, ok := want[name]; !ok {
			wrong = append(wrong, name)
		}
	}
	if len(wrong) > 0 {
		slices.Sort(wrong)
		return fmt.Errorf("%s does not pin these files as they are: %v", c.Pins, wrong)
	}
	return nil
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	digest := sha256.New()
	if _, err := io.Copy(digest, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(digest.Sum(nil)), nil
}
