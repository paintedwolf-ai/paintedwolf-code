package worker

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"syscall"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

type promoteMutation struct {
	path             string
	rootID           string
	original         []byte
	originalSize     int64
	originalSHA256   string
	originalExists   bool
	originalMode     os.FileMode
	target           []byte
	targetSourcePath string
	targetSHA256     string
	targetSize       int64
	targetExists     bool
	// authored records that the target bytes came from caller-supplied content or hunks.
	authored bool
}

func preparePromoteResolutions(task *api.WorkerTask, roots []projectroot.RootRef, paths []string, byPath map[string]api.WorkerPromoteResolution) ([]promoteMutation, error) {
	if task == nil {
		return nil, nil
	}
	promote := PromoteRootsForTask(task, roots)
	plans := make([]promoteMutation, 0, len(paths))
	for _, path := range paths {
		res, ok := byPath[path]
		if !ok {
			return nil, fmt.Errorf("promote resolution missing for %q", path)
		}
		plan, mutates, err := preparePromoteResolution(promote, task, res)
		if err != nil {
			return nil, err
		}
		if mutates {
			plans = append(plans, plan)
		}
	}
	return plans, nil
}

func preparePromoteResolution(promote PromoteRoots, task *api.WorkerTask, res api.WorkerPromoteResolution) (promoteMutation, bool, error) {
	path := strings.TrimSpace(res.Path)
	if path == "" {
		return promoteMutation{}, false, nil
	}
	action := api.WorkerPromoteResolutionAction(strings.TrimSpace(string(res.Action)))
	if action == api.WorkerPromoteResolutionActionDrop || action == api.WorkerPromoteResolutionActionKeepOurs {
		return promoteMutation{}, false, nil
	}
	identity, err := promote.locateIdentity(task, path)
	if err != nil {
		return promoteMutation{}, false, err
	}
	if action == "" || action == api.WorkerPromoteResolutionActionKeepBoth {
		if info, statErr := os.Stat(identity.Primary); statErr == nil && exceedsPromoteTextLimit(info.Size()) {
			return promoteMutation{}, false, fmt.Errorf("%q is too large for a text resolution (%d bytes > %d-byte limit); choose keep_theirs, keep_ours, or drop", path, info.Size(), promoteConflictMaxFileBytes)
		}
	}
	primarySnap, err := inspectPromoteFile(identity.Primary, promoteConflictMaxFileBytes)
	if err != nil {
		return promoteMutation{}, false, err
	}
	plan := promoteMutation{
		path: path, rootID: identity.RootID,
		original: primarySnap.content, originalSize: primarySnap.size, originalSHA256: primarySnap.sha256,
		originalExists: primarySnap.exists, originalMode: primarySnap.mode,
		targetExists: true,
	}
	switch action {
	case api.WorkerPromoteResolutionActionKeepTheirs:
		branchSnap, bErr := inspectPromoteFile(identity.Branch, promoteConflictMaxFileBytes)
		if bErr != nil {
			err = bErr
		} else if !branchSnap.exists {
			err = os.ErrNotExist
		} else if branchSnap.content != nil {
			plan.target = branchSnap.content
		} else {
			plan.targetSourcePath = identity.Branch
			plan.targetSHA256 = branchSnap.sha256
			plan.targetSize = branchSnap.size
		}
	case "", api.WorkerPromoteResolutionActionKeepBoth:
		if primarySnap.exists && (exceedsPromoteTextLimit(primarySnap.size) || primarySnap.content == nil) {
			err = fmt.Errorf("%q is too large for a text resolution (%d bytes > %d-byte limit); choose keep_theirs, keep_ours, or drop", path, primarySnap.size, promoteConflictMaxFileBytes)
		} else {
			plan.target, err = resolvedPrimaryBytes(primarySnap.content, primarySnap.exists, path, res)
		}
		plan.authored = true
	default:
		err = fmt.Errorf("unknown promote resolution action %q for %q", action, path)
	}
	if err != nil {
		return promoteMutation{}, false, err
	}
	return plan, true, nil
}

func resolvedPrimaryBytes(original []byte, originalExists bool, path string, res api.WorkerPromoteResolution) ([]byte, error) {
	if len(res.Hunks) > 0 {
		if !originalExists {
			return nil, fmt.Errorf("hunk resolution for %q requires an existing primary file", path)
		}
		return applyHunkResolutionsToBytes(original, path, res.Hunks)
	}
	if strings.TrimSpace(res.Content) == "" {
		return nil, fmt.Errorf("keep_both for %q needs merged content or hunks; choose keep_theirs, keep_ours, or drop for an overlapping edit", path)
	}
	limits := textfile.LimitsForRaw(promoteConflictMaxFileBytes)
	encoding := textfile.UTF8
	if originalExists {
		doc, _, err := textfile.Open(original, limits)
		if err != nil {
			return nil, err
		}
		encoding = doc.Encoding()
	}
	return textfile.EncodeBounded(res.Content, encoding, limits)
}

func applyHunkResolutionsToBytes(data []byte, path string, hunks []api.WorkerPromoteHunkResolution) ([]byte, error) {
	limits := textfile.LimitsForRaw(promoteConflictMaxFileBytes)
	doc, _, err := textfile.Open(data, limits)
	if err != nil {
		return nil, err
	}
	lines := splitMergeLines(doc.Text())
	normalized := append([]api.WorkerPromoteHunkResolution(nil), hunks...)
	sort.SliceStable(normalized, func(i, j int) bool {
		return normalized[i].StartLine < normalized[j].StartLine
	})
	for i, h := range normalized {
		if h.StartLine < 1 || h.EndLine < h.StartLine || h.StartLine > len(lines) || h.EndLine > len(lines) {
			return nil, fmt.Errorf("hunk range %d-%d for %q is outside the %d-line primary snapshot", h.StartLine, h.EndLine, path, len(lines))
		}
		if i > 0 && h.StartLine <= normalized[i-1].EndLine {
			return nil, fmt.Errorf("hunk range %d-%d for %q overlaps %d-%d", h.StartLine, h.EndLine, path, normalized[i-1].StartLine, normalized[i-1].EndLine)
		}
	}
	for i := len(normalized) - 1; i >= 0; i-- {
		h := normalized[i]
		start := h.StartLine - 1
		end := h.EndLine
		replacement := splitMergeLines(h.Content)
		out := make([]string, 0, len(lines)-(end-start)+len(replacement))
		out = append(out, lines[:start]...)
		out = append(out, replacement...)
		out = append(out, lines[end:]...)
		lines = out
	}
	return textfile.EncodeBounded(joinMergeLines(lines), doc.Encoding(), limits)
}

// inspectPromoteFile reads a file's metadata and SHA-256 without buffering files larger than maxInline.
// When maxInline < 0, the file is always streamed and content is left nil.
func inspectPromoteFile(path string, maxInline int64) (promotePrimarySnapshot, error) {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) || errors.Is(err, syscall.ENOTDIR) {
			return promotePrimarySnapshot{}, nil
		}
		return promotePrimarySnapshot{}, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return promotePrimarySnapshot{}, err
	}
	if info.IsDir() {
		return promotePrimarySnapshot{}, os.ErrNotExist
	}
	snap := promotePrimarySnapshot{
		exists: true,
		mode:   info.Mode().Perm(),
		size:   info.Size(),
	}
	if maxInline >= 0 && info.Size() <= maxInline {
		raw, readErr := io.ReadAll(io.LimitReader(f, maxInline+1))
		if readErr != nil {
			return promotePrimarySnapshot{}, readErr
		}
		if int64(len(raw)) <= maxInline {
			snap.content = raw
			snap.size = int64(len(raw))
			snap.sha256 = contentSHA256(raw)
			return snap, nil
		}
		h := sha256.New()
		_, _ = h.Write(raw)
		rest, copyErr := io.Copy(h, f)
		if copyErr != nil {
			return promotePrimarySnapshot{}, copyErr
		}
		snap.size = int64(len(raw)) + rest
		snap.sha256 = hex.EncodeToString(h.Sum(nil))
		return snap, nil
	}
	h := sha256.New()
	n, copyErr := io.Copy(h, f)
	if copyErr != nil {
		return promotePrimarySnapshot{}, copyErr
	}
	snap.size = n
	snap.sha256 = hex.EncodeToString(h.Sum(nil))
	return snap, nil
}

func readOptionalPromoteFile(path string) ([]byte, bool, os.FileMode, error) {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) || errors.Is(err, syscall.ENOTDIR) {
			return nil, false, 0, nil
		}
		return nil, false, 0, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, false, 0, err
	}
	if info.IsDir() {
		return nil, false, 0, os.ErrNotExist
	}
	raw, err := io.ReadAll(f)
	if err != nil {
		return nil, false, 0, err
	}
	return raw, true, info.Mode().Perm(), nil
}

func promoteMutationPaths(plans []promoteMutation) []string {
	paths := make([]string, 0, len(plans))
	for _, plan := range plans {
		paths = append(paths, plan.path)
	}
	return paths
}

func promoteMutationIdentities(plans []promoteMutation) []tools.PrimaryMutation {
	identities := make([]tools.PrimaryMutation, 0, len(plans))
	for _, plan := range plans {
		identities = append(identities, tools.PrimaryMutation{RootID: plan.rootID, RelPath: plan.path})
	}
	return identities
}

func applyOriginalPromoteMutation(promote PromoteRoots, task *api.WorkerTask, plan promoteMutation, verify func(fseffect.Target) error) error {
	if !plan.originalExists {
		return promote.dropPrimary(task, plan.path, verify)
	}
	return promote.writePrimaryBytes(task, plan.path, plan.original, &plan.originalMode, verify)
}
