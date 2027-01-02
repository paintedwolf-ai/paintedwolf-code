package checkpoint

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"slices"
	"sort"
	"time"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/sandbox"
)

// capturedView is what one hold of a view read: its changes, and copies of their contents.
type capturedView struct {
	entries                 []ManifestEntry
	blobRefs                []string
	changedBytes, baseBytes int64
	blobs                   *stagedBlobs
}

// copyBeforeHold copies the changed files while writes go on, so that the hold reads only those written
// since. What was written or removed meanwhile is for the hold to judge.
func (p *Publisher) copyBeforeHold(ctx context.Context, req PublishRequest, blobs *stagedBlobs) error {
	changes, _, err := p.changes(func(string) bool { return false })
	if err != nil {
		return err
	}
	// Do not refuse on the pre-hold list: a worker may still remove files before
	// the hold. Skip pre-copying when over the limit and let the hold decide.
	if p.checkFileLimit(changes) != nil {
		return nil
	}
	linked := make(map[layeredfs.NodeID]struct{})
	for _, ce := range changes {
		if err := ctx.Err(); err != nil {
			return err
		}
		_, copied := linked[ce.NodeID]
		if !copied && !ce.Deleted && ce.Kind == layeredfs.EntryRegular && !blobs.has(ce.Final.SHA256, ce.Final.Size) {
			linked[ce.NodeID] = struct{}{}
			ce.Final.SHA256, ce.Final.Size = "", -1 // a write may change it while it is read
			sha, err := p.stageWorkingNode(blobs, ce)
			if errors.Is(err, layeredfs.ErrStaleHandle) || errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return err
			}
			p.cfg.Core.RememberContent(ce, sha)
		}
		for _, base := range append([]layeredfs.BaseCapture{ce.Base}, req.CandidateBases[ce.Path]...) {
			if !hasContent(base) {
				continue
			}
			if _, err := p.stageBase(blobs, base); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		}
	}
	return nil
}

// changes lists the view's changes, and apart from them those that are no files of the result. A
// repository a worker created in its view is private nodes in Core. .git is never promoted as files.
func (p *Publisher) changes(reads func(rel string) bool) (changes, left []layeredfs.ChangeEntry, err error) {
	enumerated, err := p.cfg.Core.EnumerateChangesReading(true, reads)
	if err != nil {
		return nil, nil, err
	}
	changes = make([]layeredfs.ChangeEntry, 0, len(enumerated))
	for _, ce := range enumerated {
		if sandbox.OmitWorkerPath(ce.Path.Rel) {
			left = append(left, ce)
		} else {
			changes = append(changes, ce)
		}
	}
	return changes, left, nil
}

func (p *Publisher) checkFileLimit(changes []layeredfs.ChangeEntry) error {
	if p.cfg.MaxCheckpointFiles > 0 && len(changes) > p.cfg.MaxCheckpointFiles {
		return fmt.Errorf("%w: got %d files, limit %d", ErrOverlayFileLimitExceeded, len(changes), p.cfg.MaxCheckpointFiles)
	}
	return nil
}

// captureView adds the contents of changes that blobs does not have yet. The worker's writes wait for it,
// so it copies and leaves the flushing to stageCheckpoint.
func (p *Publisher) captureView(req PublishRequest, changes []layeredfs.ChangeEntry, blobs *stagedBlobs) (capturedView, error) {
	if err := p.checkFileLimit(changes); err != nil {
		return capturedView{}, err
	}
	view := capturedView{entries: make([]ManifestEntry, 0, len(changes)), blobs: blobs}
	seenLinkGroups := make(map[string]struct{})
	for _, ce := range changes {
		me, cBytes, bBytes, refs, err := p.stageChangeBlobs(view.blobs, ce, req.CandidateBases[ce.Path], seenLinkGroups)
		if err != nil {
			return view, err
		}
		view.changedBytes += cBytes
		view.baseBytes += bBytes
		view.blobRefs = append(view.blobRefs, refs...)
		view.entries = append(view.entries, me)
	}
	return view, nil
}

// stageCheckpoint makes the captured contents durable and stages the manifest that names them.
func (p *Publisher) stageCheckpoint(
	req PublishRequest,
	batch []*pendingPublish,
	view capturedView,
	inject func(FaultStage) error,
) (Manifest, []string, error) {
	retained := uniqueSortedStrings(view.blobRefs)
	view.blobs.keepOnly(retained)
	if err := view.blobs.commit(); err != nil {
		return Manifest{}, nil, err
	}
	if err := inject(FaultAfterBlobWrite); err != nil {
		return Manifest{}, nil, err
	}

	parentCheckpoints := append([]string(nil), p.cfg.ParentCheckpoints...)
	if len(req.ParentCheckpoints) > 0 {
		parentCheckpoints = append([]string(nil), req.ParentCheckpoints...)
	}
	entries, changedBytes := view.entries, view.changedBytes
	metaBytes, err := estimateMetadataBytes(entries, req.SourceObservations, req.PrivateGit)
	if err != nil {
		return Manifest{}, nil, fmt.Errorf("%w: metadata: %w", ErrInvalidManifest, err)
	}
	totalBytes := changedBytes + metaBytes + req.PrivateGit.RetainedObjectBytes
	if p.cfg.MaxCheckpointBytes > 0 && totalBytes > p.cfg.MaxCheckpointBytes {
		return Manifest{}, nil, fmt.Errorf("%w: got %d bytes, limit %d", ErrOverlayByteLimitExceeded, totalBytes, p.cfg.MaxCheckpointBytes)
	}

	triggers := make([]TriggerEvent, 0, len(batch))
	now := time.Now().UTC()
	for _, b := range batch {
		triggers = append(triggers, TriggerEvent{
			Kind:        b.req.Trigger,
			CommandID:   b.req.CommandID,
			BatchID:     b.req.BatchID,
			RequestedAt: now,
		})
	}

	manifest := Manifest{
		CheckpointID:       req.CheckpointID,
		FormatVersion:      FormatVersion,
		WorkerID:           p.cfg.WorkerID,
		TaskID:             p.cfg.TaskID,
		ProjectID:          p.cfg.ProjectID,
		SourceGeneration:   p.cfg.SourceGeneration,
		SelectedRoots:      append([]layeredfs.RootSpec(nil), p.cfg.SelectedRoots...),
		ParentCheckpoints:  parentCheckpoints,
		Trigger:            req.Trigger,
		CoalescedTriggers:  triggers,
		Entries:            entries,
		SourceObservations: append([]SourceObservation(nil), req.SourceObservations...),
		PrivateGit:         clonePrivateGit(req.PrivateGit),
		ResourceAccounting: ResourceAccounting{
			ChangedFiles:        len(entries),
			ChangedBytes:        changedBytes,
			BaseBytes:           view.baseBytes,
			MetadataBytes:       metaBytes,
			RetainedObjectBytes: req.PrivateGit.RetainedObjectBytes,
			TotalOverlayBytes:   totalBytes,
		},
		CreatedAt: now,
	}
	if req.ContentDigest != "" {
		digest, err := manifest.ContentDigest()
		if err != nil {
			return Manifest{}, nil, err
		}
		if digest != req.ContentDigest {
			return Manifest{}, nil, fmt.Errorf("%w: %s", ErrContentChanged, req.CheckpointID)
		}
	}

	err = p.cfg.Store.stageManifest(manifest, func() error {
		return inject(FaultBeforeManifestSync)
	})
	if err != nil {
		return Manifest{}, nil, err
	}
	return manifest, retained, nil
}

func (p *Publisher) stageChangeBlobs(
	blobs *stagedBlobs,
	ce layeredfs.ChangeEntry,
	candidates []layeredfs.BaseCapture,
	seenGroups map[string]struct{},
) (ManifestEntry, int64, int64, []string, error) {
	var refs []string
	var cBytes, bBytes int64

	if !ce.Deleted && ce.Kind == layeredfs.EntryRegular {
		sha, err := p.stageWorkingNode(blobs, ce)
		if err != nil {
			return ManifestEntry{}, 0, 0, nil, err
		}
		ce.Final.SHA256 = sha
		refs = append(refs, sha)
		if ce.Final.HardLinkGroup == "" {
			cBytes = ce.Final.Size
		} else if _, seen := seenGroups[ce.Final.HardLinkGroup]; !seen {
			seenGroups[ce.Final.HardLinkGroup] = struct{}{}
			cBytes = ce.Final.Size
		}
	}

	if hasContent(ce.Base) {
		bSHA, err := p.stageBase(blobs, ce.Base)
		if err != nil {
			return ManifestEntry{}, 0, 0, nil, err
		}
		ce.Base.SHA256 = bSHA
		ce.Base.BackingFile = ""
		bBytes = ce.Base.Size
		refs = append(refs, bSHA)
	}

	var storedCandidates []layeredfs.BaseCapture
	for _, cand := range candidates {
		if hasContent(cand) {
			cSHA, err := p.stageBase(blobs, cand)
			if err != nil {
				return ManifestEntry{}, 0, 0, nil, err
			}
			cand.SHA256 = cSHA
			cand.BackingFile = ""
			refs = append(refs, cSHA)
		}
		storedCandidates = append(storedCandidates, cand)
	}

	me := ManifestEntry{
		Path:              ce.Path,
		Kind:              ce.Kind,
		Deleted:           ce.Deleted,
		DirectoryReplaced: ce.DirectoryReplaced,
		ContentChanged:    ce.ContentChanged,
		MetadataChanged:   ce.MetadataChanged,
		Final:             ce.Final,
		Base:              ce.Base,
		CandidateBases:    storedCandidates,
	}
	return me, cBytes, bBytes, refs, nil
}

func hasContent(base layeredfs.BaseCapture) bool {
	return base.Kind == layeredfs.EntryRegular && (base.BackingFile != "" || base.SHA256 != "")
}

func (p *Publisher) stageWorkingNode(blobs *stagedBlobs, ce layeredfs.ChangeEntry) (string, error) {
	if blobs.has(ce.Final.SHA256, ce.Final.Size) {
		return ce.Final.SHA256, nil
	}
	rc, err := p.cfg.Core.OpenBackingReader(ce.NodeID, ce.Generation)
	if err != nil {
		return "", err
	}
	defer func() { _ = rc.Close() }()
	return blobs.add(rc, ce.Final.SHA256, ce.Final.Size)
}

func (p *Publisher) stageBase(blobs *stagedBlobs, base layeredfs.BaseCapture) (string, error) {
	if blobs.has(base.SHA256, base.Size) {
		return base.SHA256, nil
	}
	if base.BackingFile != "" {
		bf, err := os.Open(base.BackingFile)
		if err != nil {
			return "", err
		}
		defer func() { _ = bf.Close() }()
		return blobs.add(bf, base.SHA256, base.Size)
	}
	if _, err := p.cfg.Store.VerifyBlob(base.SHA256, base.Size); err != nil {
		return "", err
	}
	return base.SHA256, nil
}

func clonePrivateGit(in PrivateGitSnapshot) PrivateGitSnapshot {
	out := in
	if len(in.Refs) > 0 {
		out.Refs = make(map[string]string, len(in.Refs))
		for k, v := range in.Refs {
			out.Refs[k] = v
		}
	}
	if len(in.Roots) > 0 {
		out.Roots = make(map[string]RootGitRefs, len(in.Roots))
		for id, root := range in.Roots {
			root.Refs = maps.Clone(root.Refs)
			out.Roots[id] = root
		}
	}
	out.Unsaved = slices.Clone(in.Unsaved)
	out.ObjectCheckpoints = slices.Clone(in.ObjectCheckpoints)
	if len(in.RetainedObjects) > 0 {
		out.RetainedObjects = append([]string(nil), in.RetainedObjects...)
	}
	return out
}

func mergeBatchRequests(p *Publisher, batch []*pendingPublish) PublishRequest {
	first := batch[0].req
	if first.CheckpointID == "" {
		seq := p.seq.Add(1)
		first.CheckpointID = fmt.Sprintf("chk-%s-%06d", p.cfg.WorkerID, seq)
	}
	for i := 1; i < len(batch); i++ {
		r := batch[i].req
		first.SourceObservations = append(first.SourceObservations, r.SourceObservations...)
		if r.PrivateGit.HeadRef != "" {
			first.PrivateGit = r.PrivateGit
		}
		if r.Git != nil {
			first.Git = r.Git
		}
		for k, v := range r.CandidateBases {
			if first.CandidateBases == nil {
				first.CandidateBases = make(map[layeredfs.QualifiedPath][]layeredfs.BaseCapture)
			}
			first.CandidateBases[k] = v
		}
		if len(r.ParentCheckpoints) > 0 && len(first.ParentCheckpoints) == 0 {
			first.ParentCheckpoints = append([]string(nil), r.ParentCheckpoints...)
		}
		if r.CommitRetention != nil && first.CommitRetention == nil {
			first.CommitRetention = r.CommitRetention
		}
		if r.FaultInjector != nil {
			first.FaultInjector = r.FaultInjector
		}
	}
	return first
}

func estimateMetadataBytes(entries []ManifestEntry, obs []SourceObservation, git PrivateGitSnapshot) (int64, error) {
	raw, err := json.Marshal(struct {
		E []ManifestEntry
		O []SourceObservation
		G PrivateGitSnapshot
	}{entries, obs, git})
	return int64(len(bytes.TrimSpace(raw))), err
}

func uniqueSortedStrings(in []string) []string {
	set := make(map[string]struct{}, len(in))
	for _, s := range in {
		if s != "" {
			set[s] = struct{}{}
		}
	}
	out := make([]string, 0, len(set))
	for s := range set {
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}
