package programtest

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/pkg/api"
)

// ScaleCorpusSeed is the fixed deterministic seed for the scale corpus.
const ScaleCorpusSeed uint64 = 701

// ScaleCorpusOptions configures the deterministic scale tree generator.
type ScaleCorpusOptions struct {
	Dirs             int    // e.g. 1000 for 100k, 100 for 10k, 0 for empty
	FilesPerDir      int    // e.g. 100
	TargetCount      int    // default 10 uniquely named targets in first 10 shuffled dirs
	SharedPrefixDecl int    // default 250 distinct files sharing declaration prefix SearchSource
	IncludeDecoys    bool   // create sibling-checkout and denied-root decoys outside main root
	Seed             uint64 // defaults to ScaleCorpusSeed (701)
}

// ScaleCorpusManifest records exact generated locations and deterministic content hash.
type ScaleCorpusManifest struct {
	Seed            uint64   `json:"seed"`
	RootDir         string   `json:"root_dir"`
	SiblingDir      string   `json:"sibling_dir,omitempty"`
	DeniedDir       string   `json:"denied_dir,omitempty"`
	Dirs            int      `json:"dirs"`
	Files           int      `json:"files"`
	HalfMatchCount  int      `json:"half_match_count"`
	TargetPaths     []string `json:"target_paths"`
	PrefixDeclPaths []string `json:"prefix_decl_paths"`
	FixtureSHA256   string   `json:"fixture_sha256"`
}

// GenerateScaleCorpus creates the deterministic seed-701 scale corpus under rootDir
// (and optional unselected sibling/denied decoy directories under parentDir).
func GenerateScaleCorpus(tb testing.TB, parentDir string, opts ScaleCorpusOptions) ScaleCorpusManifest {
	tb.Helper()
	seed := opts.Seed
	if seed == 0 {
		seed = ScaleCorpusSeed
	}
	targetCount := opts.TargetCount
	if targetCount == 0 && opts.Dirs > 0 {
		targetCount = min(10, opts.Dirs)
	}
	sharedDecl := opts.SharedPrefixDecl
	if sharedDecl == 0 && opts.Dirs*opts.FilesPerDir > 0 {
		sharedDecl = min(250, opts.Dirs*opts.FilesPerDir)
	}

	rootDir := filepath.Join(parentDir, "checkout")
	testutil.FailErr(tb, "mkdir checkout", os.MkdirAll(rootDir, 0o750))

	manifest := ScaleCorpusManifest{
		Seed:    seed,
		RootDir: rootDir,
		Dirs:    opts.Dirs,
	}

	// Select target directories deterministically using SHA-256(seed:dir) order
	// so Go and Python (CF06/CF07) choose identical directories and hashes.
	type dirRank struct {
		dir  int
		rank [32]byte
	}
	ranks := make([]dirRank, opts.Dirs)
	for d := 0; d < opts.Dirs; d++ {
		ranks[d] = dirRank{dir: d, rank: sha256.Sum256([]byte(fmt.Sprintf("%d:%04d", seed, d)))}
	}
	sort.Slice(ranks, func(i, j int) bool {
		for k := range 32 {
			if ranks[i].rank[k] != ranks[j].rank[k] {
				return ranks[i].rank[k] < ranks[j].rank[k]
			}
		}
		return ranks[i].dir < ranks[j].dir
	})
	targetDirs := make(map[int]int, targetCount)
	for i := 0; i < targetCount && i < len(ranks); i++ {
		targetDirs[ranks[i].dir] = i
	}

	hasher := sha256.New()
	halfPerDir := opts.FilesPerDir / 2
	fileSeq := 0
	for d := 0; d < opts.Dirs; d++ {
		dirRel := fmt.Sprintf("d%04d", d)
		dirAbs := filepath.Join(rootDir, dirRel)
		testutil.FailErr(tb, "mkdir scale dir", os.MkdirAll(dirAbs, 0o750))

		targetIdx, isTargetDir := targetDirs[d]
		for f := 0; f < opts.FilesPerDir; f++ {
			var name string
			if isTargetDir {
				switch {
				case f == 0:
					name = fmt.Sprintf("crossbar_target_%02d.go", targetIdx)
				case f <= halfPerDir:
					name = fmt.Sprintf("half_f%06d.go", fileSeq)
					manifest.HalfMatchCount++
				default:
					name = fmt.Sprintf("rest_f%06d.go", fileSeq)
				}
			} else if f < halfPerDir {
				name = fmt.Sprintf("half_f%06d.go", fileSeq)
				manifest.HalfMatchCount++
			} else {
				name = fmt.Sprintf("rest_f%06d.go", fileSeq)
			}
			rel := dirRel + "/" + name
			var declName string
			if fileSeq < sharedDecl {
				declName = fmt.Sprintf("SearchSourceItem%03d", fileSeq)
				manifest.PrefixDeclPaths = append(manifest.PrefixDeclPaths, rel)
			} else {
				declName = fmt.Sprintf("Sym%06d", fileSeq)
			}
			body := fmt.Sprintf("package %s\n\nfunc %s() int { return %d }\n", dirRel, declName, fileSeq)
			if isTargetDir && f == 0 {
				body += "// xqztarget marker\n"
				manifest.TargetPaths = append(manifest.TargetPaths, rel)
			}
			testutil.FailErr(tb, "write scale file", writeCorpusFile(dirAbs, name, []byte(body)))
			_, _ = fmt.Fprintf(hasher, "%s\x00%s\x00", rel, body)
			fileSeq++
		}
	}
	manifest.Files = fileSeq
	sort.Strings(manifest.TargetPaths)
	sort.Strings(manifest.PrefixDeclPaths)

	if opts.IncludeDecoys && targetCount > 0 {
		siblingDir := filepath.Join(parentDir, "sibling-checkout")
		deniedDir := filepath.Join(parentDir, "denied-root")
		testutil.FailErr(tb, "mkdir sibling", os.MkdirAll(siblingDir, 0o750))
		testutil.FailErr(tb, "mkdir denied", os.MkdirAll(deniedDir, 0o750))
		manifest.SiblingDir = siblingDir
		manifest.DeniedDir = deniedDir
		half := max(1, targetCount/2)
		for i := 0; i < targetCount; i++ {
			name := fmt.Sprintf("crossbar_target_%02d.go", i)
			body := fmt.Sprintf("package decoy\n\nfunc SearchSourceDecoy%02d() int { return %d }\n", i, i)
			dest := siblingDir
			if i >= half {
				dest = deniedDir
			}
			testutil.FailErr(tb, "write decoy", writeCorpusFile(dest, name, []byte(body)))
		}
	}

	manifest.FixtureSHA256 = hex.EncodeToString(hasher.Sum(nil))
	return manifest
}

func writeCorpusFile(root, rel string, data []byte) error {
	_, err := fseffect.Replace(fseffect.ReplaceRequest{
		Location: fseffect.Location{Root: root, Rel: rel},
		Source:   bytes.NewReader(data),
		Mode:     0o600,
	})
	return err
}

// AdversarialCorpusManifest records created adversarial paths and platform notes.
type AdversarialCorpusManifest struct {
	RootDir           string   `json:"root_dir"`
	DeniedDir         string   `json:"denied_dir,omitempty"`
	HasLFName         bool     `json:"has_lf_name"`
	HasSymlinkLoop    bool     `json:"has_symlink_loop"`
	PlatformNotes     []string `json:"platform_notes"`
	DeterministicHash string   `json:"deterministic_hash"`
}

// GenerateAdversarialCorpus populates rootDir with A01/A02/A06/A08/A11/A12/A14
// correctness fixtures and registers cleanup for permission-restricted directories.
func GenerateAdversarialCorpus(tb testing.TB, rootDir string) AdversarialCorpusManifest {
	tb.Helper()
	testutil.FailErr(tb, "mkdir adversarial root", os.MkdirAll(rootDir, 0o750))

	m := AdversarialCorpusManifest{RootDir: rootDir}
	files := map[string]string{
		".gitignore":            "ignored.go\n!kept.go\nbuild_ignored/\n",
		".hidden.go":            "package hidden\nfunc HiddenFunc() {}\n",
		".secret/nested.go":     "package secret\nfunc SecretFunc() {}\n",
		"ignored.go":            "package main\nfunc IgnoredFunc() {}\n",
		"kept.go":               "package main\nfunc KeptFunc() {}\n",
		"build_ignored/skip.go": "package skip\nfunc SkipFunc() {}\n",
		"a-b/x.go":              "package ab1\nfunc PunctHyphen() {}\n",
		"a.b/x.go":              "package ab2\nfunc PunctDot() {}\n",
		"a/b/x.go":              "package ab3\nfunc PunctSlash() {}\n",
		"a_b/x.go":              "package ab4\nfunc PunctUnderscore() {}\n",
		"a!b/x.go":              "package ab5\nfunc PunctBang() {}\n",
		"dir.go/nested.go":      "package dirgo\nfunc DirNamedLikeFile() {}\n",
		"café.go":               "package utf8\nfunc CafeFunc() {}\n",
		"demo.c":                "int SearchSource(void) { return 1; }\nint SearchSocket(void) { return 2; }\n",
		"demo.py":               "def SearchSourcePy():\n    return 1\n",
		"demo.ts":               "export function SearchSourceTs(): number { return 1; }\n",
		"demo.rs":               "pub fn search_source_rs() -> i32 { 1 }\n",
		"tags":                  "!_TAG_FILE_SORTED\t1\t/0=unsorted, 1=sorted, 2=foldcase/\nSearchSocket\tdemo.c\t2;\"\tkind:f\tline:2\nSearchSource\tdemo.c\t1;\"\tkind:f\tline:1\n",
		"tags.unsorted":         "!_TAG_FILE_SORTED\t0\t/0=unsorted/\nZeta\tdemo.c\t2;\"\tkind:f\tline:2\nAlpha\tdemo.c\t1;\"\tkind:f\tline:1\n",
		"tags.foldcase":         "!_TAG_FILE_SORTED\t2\t/2=foldcase/\nalpha\tdemo.c\t1;\"\tkind:f\tline:1\nBeta\tdemo.c\t2;\"\tkind:f\tline:2\n",
		"tags.malformed":        "broken-line-without-tabs\n",
	}

	keys := make([]string, 0, len(files))
	for k := range files {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	hasher := sha256.New()
	for _, rel := range keys {
		testutil.FailErr(tb, "write "+rel, writeCorpusFile(rootDir, filepath.FromSlash(rel), []byte(files[rel])))
		_, _ = fmt.Fprintf(hasher, "%s\x00%s\n", rel, files[rel])
	}

	addPlatformCorpusEntries(tb, rootDir, &m)

	m.DeterministicHash = hex.EncodeToString(hasher.Sum(nil))
	return m
}

// NormalizedProgramOutcome strips run IDs and transient timing from a ProgramOutcome
// for deterministic parity comparisons across catalog on/off and base/candidate runs.
type NormalizedProgramOutcome struct {
	Outcome          string                  `json:"outcome,omitempty"`
	State            api.CommandProgramState `json:"state"`
	Status           int                     `json:"status"`
	StopCode         string                  `json:"stop_code,omitempty"`
	StdoutSHA256     string                  `json:"stdout_sha256"`
	StdoutBytes      int                     `json:"stdout_bytes"`
	Stderr           string                  `json:"stderr"`
	Truncated        bool                    `json:"truncated,omitempty"`
	RefusalCode      string                  `json:"refusal_code,omitempty"`
	ExecutedChildren int                     `json:"executed_children"`
	CompletedEffects int                     `json:"completed_effects"`
	UncertainEffects int                     `json:"uncertain_effects"`
}

// NormalizeProgramOutcome extracts stable semantic fields from a ProgramOutcome.
func NormalizeProgramOutcome(out command.ProgramOutcome) NormalizedProgramOutcome {
	sum := sha256.Sum256([]byte(out.Stdout))
	n := NormalizedProgramOutcome{
		Outcome:          out.Outcome,
		State:            out.State,
		Status:           out.Status,
		StopCode:         out.StopCode,
		StdoutSHA256:     hex.EncodeToString(sum[:]),
		StdoutBytes:      len(out.Stdout),
		Stderr:           strings.TrimSpace(out.Stderr),
		Truncated:        out.Truncated,
		ExecutedChildren: out.ExecutedChildren,
		CompletedEffects: out.CompletedEffects,
		UncertainEffects: out.UncertainEffects,
	}
	if out.Refusal != nil {
		n.RefusalCode = out.Refusal.Code
	}
	return n
}
