package checkpoint

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/layeredfs"
)

const (
	transactionVersion     = 1
	transactionJournalName = "transaction.json"

	// transactionPhasePrepared proves no target has changed, so failure only discards the record.
	transactionPhasePrepared = "prepared"
	// transactionPhaseApplying is durable before the first target mutation.
	transactionPhaseApplying = "applying"
)

// TransactionStep names a durable boundary inside a promotion.
type TransactionStep string

const (
	StepPermissionsChanged TransactionStep = "permissions-changed"
	StepPrepared           TransactionStep = "prepared"
	StepRecordingTargets   TransactionStep = "recording-targets"
	StepOriginalRetained   TransactionStep = "original-retained"
	StepApplying           TransactionStep = "applying"
	StepTargetMutated      TransactionStep = "target-mutated"
	StepFilesApplied       TransactionStep = "files-applied"
)

// errAppliedTwice refuses a second set of changes: a transaction has one before-image and one
// after-image of each target.
var errAppliedTwice = errors.New("checkpoint: promotion transaction has its changes already")

// ErrTransactionUnfinished refuses to start over a promotion recovery has not settled.
const ErrTransactionUnfinished Error = "checkpoint: unfinished promotion transaction requires recovery"

// AuthorizedGitDir binds one root's exact verified Git metadata directories
// (gitdir and common dir), preventing cross-root authorization and prefix widening.
type AuthorizedGitDir struct {
	GitDir    string
	CommonDir string
}

// TransactionConfig places one promotion's durable record. Dir belongs to this transaction alone.
type TransactionConfig struct {
	Dir                   string
	ID                    string
	AuthorizedGitDirs     []string
	AuthorizedRootGitDirs map[string]AuthorizedGitDir
	// ReadLanded observes the written contents before the final permissions can block reads.
	ReadLanded func(map[string]LandedChange) error
	// DeferPermissions keeps targets accessible through the caller's last checks.
	// FinishLanding must succeed before recording a successful promotion.
	DeferPermissions bool
	Reached          func(step TransactionStep, path string) error
	RetainLink       func(fseffect.HardLinkRequest) error
}

// Transaction is the one promotion transaction. Every target effect has a durable undo before it
// happens, a failed promotion restores the original target before it returns, and a crash leaves a
// record that recovery rolls back. Nothing waits on a retry to complete a partial promotion.
type Transaction struct {
	requested          map[layeredfs.QualifiedPath]placedChange
	permissionsPending bool
	cfg                TransactionConfig
	dir                string
	targets            *promotionTargets
	journal            transactionJournal
	index              map[layeredfs.QualifiedPath]int
	keepOriginals      bool
	closed             bool

	// respelled are the targets that have another target's place in another spelling. Such a target
	// exists only while the project lists it in its own spelling.
	respelled map[layeredfs.QualifiedPath]bool
}

// transactionJournal is the durable fact a restart acts on, including the absolute roots it needs.
type transactionJournal struct {
	Version      int                       `json:"version"`
	ID           string                    `json:"id"`
	Phase        string                    `json:"phase"`
	RollingBack  bool                      `json:"rolling_back,omitempty"`
	Roots        map[string]rootIdentity   `json:"roots,omitempty"`
	GitDirs      map[string]gitDirIdentity `json:"git_dirs,omitempty"`
	Checkpoint   *journalCheckpoint        `json:"checkpoint,omitempty"`
	Records      []string                  `json:"records,omitempty"`
	PriorRecords map[string]string         `json:"prior_records,omitempty"`
	PendingSlots []string                  `json:"pending_slots,omitempty"`
	Targets      []targetUndo              `json:"targets,omitempty"`
	Refs         []refUndo                 `json:"refs,omitempty"`
}

type journalCheckpoint struct {
	StoreDir      string `json:"store_dir"`
	ID            string `json:"id"`
	WorkerID      string `json:"worker_id"`
	PrimaryRootID string `json:"primary_root_id,omitempty"`
}

type targetUndo struct {
	ParentOnly bool                    `json:"parent_only,omitempty"`
	BeforeID   string                  `json:"before_id,omitempty"`
	AfterID    string                  `json:"after_id,omitempty"`
	Path       layeredfs.QualifiedPath `json:"path"`
	Before     targetImage             `json:"before"`
	After      targetImage             `json:"after"`
	// Prior are states between Before and After: a target that one change takes away and a later one
	// makes again is absent in between.
	Prior []targetImage `json:"prior,omitempty"`
}

type targetImage struct {
	Kind           layeredfs.EntryKind      `json:"kind"`
	Mode           os.FileMode              `json:"mode,omitempty"`
	SHA256         string                   `json:"sha256,omitempty"`
	Size           int64                    `json:"size,omitempty"`
	LinkTarget     string                   `json:"link_target,omitempty"`
	Xattrs         map[string][]byte        `json:"xattrs,omitempty"`
	HardLinkSource *layeredfs.QualifiedPath `json:"hard_link_source,omitempty"`
	HardLinkGroup  string                   `json:"hard_link_group,omitempty"`
	RetainedSlot   string                   `json:"retained_slot,omitempty"`
	body           []byte
	identity       string
	links          uint64
	managed        bool
	tree           map[string]fseffect.TreeEntry
}

type refUndo struct {
	RootID string `json:"root_id,omitempty"`
	Name   string `json:"name"`
	Before string `json:"before,omitempty"`
	After  string `json:"after"`
}

// BeginTransaction durably opens a promotion. A record already in Dir is an unsettled promotion, so
// it refuses; slots left without a record carry no authority and are cleared.
func BeginTransaction(cfg TransactionConfig) (*Transaction, error) {
	if !filepath.IsAbs(cfg.Dir) || !safeComponent(cfg.ID) {
		return nil, fmt.Errorf("%w: transaction dir %q id %q", ErrInvalidManifest, cfg.Dir, cfg.ID)
	}
	if _, err := os.Lstat(filepath.Join(cfg.Dir, transactionJournalName)); err == nil {
		return nil, fmt.Errorf("%w: %s", ErrTransactionUnfinished, cfg.ID)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if err := os.RemoveAll(cfg.Dir); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(cfg.Dir, 0o700); err != nil {
		return nil, err
	}
	if err := syncDir(filepath.Dir(cfg.Dir)); err != nil {
		return nil, err
	}
	txn := newTransaction(cfg, transactionJournal{Version: transactionVersion, ID: cfg.ID, Phase: transactionPhasePrepared})
	if err := txn.saveJournal(txn.journal); err != nil {
		return nil, err
	}
	if err := txn.reach(StepPrepared, ""); err != nil {
		return nil, errors.Join(err, txn.closeRecord())
	}
	return txn, nil
}

func newTransaction(cfg TransactionConfig, journal transactionJournal) *Transaction {
	if cfg.RetainLink == nil {
		cfg.RetainLink = fseffect.HardLink
	}
	roots := make(map[string]string, len(journal.Roots))
	index := make(map[layeredfs.QualifiedPath]int, len(journal.Targets))
	for id, root := range journal.Roots {
		roots[id] = root.Path
	}
	respelled := map[layeredfs.QualifiedPath]bool{}
	spellings := map[layeredfs.QualifiedPath]layeredfs.QualifiedPath{}
	for i, target := range journal.Targets {
		index[target.Path] = i
		// Folding that the volume may not have costs no more than a look at the listing.
		place := loosely(target.Path)
		if other, known := spellings[place]; known {
			respelled[other], respelled[target.Path] = true, true
		}
		spellings[place] = target.Path
	}
	targets := &promotionTargets{roots: roots}
	targets.holdRoots()
	return &Transaction{
		cfg: cfg, dir: cfg.Dir, journal: journal, index: index, targets: targets,
		respelled: respelled,
	}
}

// RecoverTransaction rolls back a promotion a crash left in dir. It is idempotent, and a record it
// cannot trust refuses without changing the record or any target.
func RecoverTransaction(ctx context.Context, cfg TransactionConfig) (found bool, err error) {
	txn := newTransaction(cfg, transactionJournal{})
	journal, found, err := txn.loadJournal()
	if err != nil || !found {
		return found, err
	}
	return true, newTransaction(cfg, journal).rollback(ctx)
}

// TransactionRemains is what an interrupted promotion left in its targets.
type TransactionRemains struct {
	// Blocked says why rollback would refuse. It is nil when rollback can run.
	Blocked error
	// Changed holds the absolute paths of files that are not known to be in
	// their state from before the promotion.
	Changed []string
}

// InspectTransaction reports on the promotion a crash left in cfg.Dir and
// changes nothing.
func InspectTransaction(cfg TransactionConfig) TransactionRemains {
	journal, found, err := newTransaction(cfg, transactionJournal{}).loadJournal()
	if !found || (err == nil && journal.Phase == transactionPhasePrepared) {
		return TransactionRemains{Blocked: err}
	}
	txn := newTransaction(cfg, journal)
	defer txn.targets.releaseRoots()
	if err == nil {
		err = txn.validateTargets(journal)
	}
	remains := TransactionRemains{Blocked: err}
	for _, target := range journal.Targets {
		current, err := txn.captureTarget(target.Path)
		// A directory where one was, or where nothing was, took no file away. One in
		// place of a file or symlink did.
		directoryOnly := current.Kind == layeredfs.EntryDirectory && (target.Before.Kind == layeredfs.EntryDirectory || target.Before.Kind == layeredfs.EntryAbsent)
		if err == nil && (directoryOnly || sameTarget(current, target.Before)) {
			continue
		}
		remains.Changed = append(remains.Changed, filepath.Join(journal.Roots[target.Path.RootID].Path, target.Path.Rel))
	}
	return remains
}

// ReadTransactionID names the promotion recorded in dir, for settlement against its commit fact.
func ReadTransactionID(dir string) (string, bool, error) {
	path := filepath.Join(dir, transactionJournalName)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if !info.Mode().IsRegular() {
		return "", false, ErrInvalidManifest
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", false, err
	}
	var journal transactionJournal
	if err := decodeStrict(raw, &journal); err != nil {
		return "", false, err
	}
	return journal.ID, true, nil
}

// RemoveTransactionRecord settles a promotion whose commit fact is durable elsewhere.
func RemoveTransactionRecord(dir string) error {
	if err := os.Remove(filepath.Join(dir, transactionJournalName)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := syncDirIfPresent(dir); err != nil {
		return err
	}
	return os.RemoveAll(dir)
}

func syncDirIfPresent(dir string) error {
	if err := syncDir(dir); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// ApplyChanges records all target originals, runs verify (when non-nil) before the first write,
// and applies the caller's exact changes under this transaction's undo.
func (txn *Transaction) ApplyChanges(ctx context.Context, roots map[string]string, changes []PlannedChange, verify func() error) error {
	if err := applyTransactionChanges(ctx, txn, roots, changes, verify); err != nil {
		return errors.Join(err, txn.rollback(context.WithoutCancel(ctx)))
	}
	return nil
}

func applyTransactionChanges(ctx context.Context, txn *Transaction, roots map[string]string, changes []PlannedChange, verify func() error) error {
	if txn.closed {
		return errors.New("checkpoint: promotion transaction is closed")
	}
	if len(txn.journal.Targets) > 0 {
		return errAppliedTwice
	}
	if err := txn.addRoots(roots); err != nil {
		return err
	}
	changes, names, err := txn.canonicalChanges(changes)
	if err != nil {
		return err
	}
	if err := txn.addTargets(changes, names); err != nil {
		return err
	}
	return txn.mutateTargets(ctx, changes, verify, nil)
}

// mutateTargets verifies recorded originals against the review before marking the journal applying,
// then mutates each target once.
func (txn *Transaction) mutateTargets(ctx context.Context, changes []PlannedChange, verify func() error, fault func(ApplyFaultStage) error) error {
	if verify != nil {
		if err := verify(); err != nil {
			return err
		}
	}
	txn.journal.Phase = transactionPhaseApplying
	if err := txn.saveJournal(txn.journal); err != nil {
		return err
	}
	if err := txn.reach(StepApplying, ""); err != nil {
		return err
	}
	if err := txn.openOriginalFolders(); err != nil {
		return err
	}
	txn.targets.recordPostimage = txn.recordPostimage
	defer func() { txn.targets.recordPostimage = nil }()
	for _, change := range changes {
		if err := context.Cause(ctx); err != nil {
			return err
		}
		current, err := txn.verifyRecorded(change)
		if err != nil {
			return err
		}
		if removesTree(change.Action) && current.Kind == layeredfs.EntryDirectory {
			current.tree, err = txn.verifyRecordedTree(change.Path, current)
			if err != nil {
				return err
			}
		}
		if idx, ok := txn.index[change.Path]; ok {
			after := txn.journal.Targets[idx].After
			change.Mode = after.workingMode()
			if change.Action == ActionWriteRegular || change.Action == ActionReplaceDirWithRegular {
				change.MergedSHA256 = after.SHA256
				if after.body != nil {
					change.MergedBytes = after.body
				}
			}
		}
		if err := txn.targets.applyPlannedChange(change, current); err != nil {
			return err
		}
		if err := txn.reach(StepTargetMutated, pathKey(change.Path)); err != nil {
			return err
		}
		if fault != nil {
			if err := fault(ApplyFaultMidFileApply); err != nil {
				return err
			}
		}
	}
	if err := context.Cause(ctx); err != nil {
		return err
	}
	if err := observeLanding(ctx, txn, txn.cfg.ReadLanded, true); err != nil {
		return err
	}
	if txn.cfg.DeferPermissions {
		txn.permissionsPending = true
		return nil
	}
	return txn.finishPermissions()
}

// verifyRecorded returns what the target holds and refuses one that another program changed after
// it was recorded. A directory an earlier change made implicitly has no meaningful recorded state
// until its own change runs.
func (txn *Transaction) verifyRecorded(change PlannedChange) (targetImage, error) {
	if change.Action == ActionNoop || change.Action == ActionMkdir {
		return targetImage{}, nil
	}
	current, err := txn.captureTarget(change.Path)
	if err != nil {
		return current, err
	}
	idx, known := txn.index[change.Path]
	if !known {
		return current, fmt.Errorf("checkpoint: unrecorded target %s", pathKey(change.Path))
	}
	if !txn.journal.Targets[idx].holds(current) {
		return current, fmt.Errorf("%w: path %s changed during promotion", ErrStalePreviewTargetChanged, pathKey(change.Path))
	}
	return current, nil
}

// verifyRecordedTree confirms that every recorded descendant beneath dir still matches its
// recorded state and returns the exact entry table for conditional tree removal.
func (txn *Transaction) verifyRecordedTree(dir layeredfs.QualifiedPath, current targetImage) (map[string]fseffect.TreeEntry, error) {
	entries := map[string]fseffect.TreeEntry{
		".": {Rel: ".", Kind: "dir", Mode: current.Mode.Perm()},
	}
	for _, target := range txn.journal.Targets {
		if !isBeneath(target.Path, dir) {
			continue
		}
		child, err := txn.captureTarget(target.Path)
		if err != nil {
			return nil, err
		}
		if !target.holds(child) {
			return nil, fmt.Errorf("%w: path %s changed during promotion", ErrStalePreviewTargetChanged, pathKey(target.Path))
		}
		if child.Kind == layeredfs.EntryAbsent {
			continue
		}
		rel, err := filepath.Rel(dir.Rel, target.Path.Rel)
		if err != nil {
			return nil, err
		}
		rel = filepath.ToSlash(rel)
		switch child.Kind {
		case layeredfs.EntryDirectory:
			entries[rel] = fseffect.TreeEntry{Rel: rel, Kind: "dir", Mode: child.Mode.Perm()}
		case layeredfs.EntryRegular:
			entries[rel] = fseffect.TreeEntry{Rel: rel, Kind: "file", Mode: child.Mode.Perm(), SHA256: child.SHA256, Size: child.Size}
		case layeredfs.EntrySymlink:
			entries[rel] = fseffect.TreeEntry{Rel: rel, Kind: "symlink", Target: child.LinkTarget}
		default:
			return nil, fmt.Errorf("checkpoint: unsupported target entry kind %q", child.Kind)
		}
	}
	return entries, nil
}

// occupant is the image as the publication of its replacement compares it.
func (image targetImage) occupant() fseffect.Occupant {
	switch image.Kind {
	case layeredfs.EntryRegular:
		return fseffect.Occupant{Exists: true, SHA256: image.SHA256}
	case layeredfs.EntrySymlink:
		digest := sha256.Sum256([]byte(image.LinkTarget))
		return fseffect.Occupant{Exists: true, Type: os.ModeSymlink, SHA256: hex.EncodeToString(digest[:])}
	case layeredfs.EntryDirectory:
		return fseffect.Occupant{Exists: true, Type: os.ModeDir}
	}
	return fseffect.Occupant{}
}

func (target targetUndo) holds(current targetImage) bool {
	if sameTarget(current, target.Before) || sameTarget(current, target.After) {
		return true
	}
	return slices.ContainsFunc(target.Prior, func(prior targetImage) bool { return sameTarget(current, prior) })
}

// JoinRecords names durable files this promotion writes, before they are written, so rollback
// removes new records or restores pre-existing records with the effects they describe.
func (txn *Transaction) JoinRecords(paths ...string) error {
	for _, path := range paths {
		if !filepath.IsAbs(path) {
			return fmt.Errorf("%w: record path %q", ErrInvalidManifest, path)
		}
		if !slices.Contains(txn.journal.Records, path) {
			if err := backupExistingRecord(txn.dir, &txn.journal, path); err != nil {
				return err
			}
			txn.journal.Records = append(txn.journal.Records, path)
		}
	}
	return txn.saveJournal(txn.journal)
}

// Commit settles a promotion whose commit fact is durable, leaving its effects in place.
func (txn *Transaction) Commit() error {
	if txn.permissionsPending && !txn.closed {
		return ErrTransactionUnfinished
	}
	if txn.closed {
		return nil
	}
	return txn.closeRecord()
}

// Rollback restores the original target and removes this promotion's records. Rolling back a closed
// transaction does nothing, so failure paths need not know whether an apply already rolled back.
func (txn *Transaction) Rollback(ctx context.Context) error {
	if txn.closed {
		return nil
	}
	return txn.rollback(ctx)
}

func (txn *Transaction) rollback(ctx context.Context) error {
	txn.targets.recordPostimage = nil
	journal := txn.journal
	if journal.Phase == transactionPhasePrepared {
		return txn.closeRecord()
	}
	if err := txn.openForRollback(); err != nil {
		return err
	}
	journal.RollingBack = true
	txn.journal = journal
	if err := txn.saveJournal(journal); err != nil {
		return err
	}
	if err := txn.rollbackRefs(ctx, journal.Refs); err != nil {
		return err
	}
	if err := txn.restoreTargets(journal.Targets); err != nil {
		return err
	}
	for _, record := range journal.Records {
		if err := restoreOrRemoveRecord(txn.dir, journal.PriorRecords, record); err != nil {
			return err
		}
	}
	return txn.closeRecord()
}

func backupExistingRecord(txnDir string, journal *transactionJournal, path string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if journal.PriorRecords == nil {
		journal.PriorRecords = make(map[string]string)
	}
	slot := fmt.Sprintf("record-backup-%06d", len(journal.PriorRecords))
	if err := writeAtomicJSONOrText(txnDir, slot, raw, 0o600); err != nil {
		return err
	}
	journal.PriorRecords[path] = slot
	return nil
}

func restoreOrRemoveRecord(txnDir string, prior map[string]string, record string) error {
	dir := filepath.Dir(record)
	if slot, existed := prior[record]; existed {
		raw, err := os.ReadFile(filepath.Join(txnDir, slot))
		if err != nil {
			return err
		}
		return writeAtomicJSONOrText(dir, filepath.Base(record), raw, 0o600)
	}
	if err := os.Remove(record); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return syncDirIfPresent(dir)
}

// closeRecord drops the journal first: slots without a journal are inert, while a journal without
// its slots could never be recovered.
func (txn *Transaction) closeRecord() error {
	if err := RemoveTransactionRecord(txn.dir); err != nil {
		return err
	}
	txn.targets.releaseRoots()
	txn.closed = true
	return nil
}

func (txn *Transaction) reach(step TransactionStep, path string) error {
	if txn.cfg.Reached == nil {
		return nil
	}
	return txn.cfg.Reached(step, path)
}

func (txn *Transaction) retainedDir() string  { return filepath.Join(txn.dir, "retained") }
func (txn *Transaction) originalsDir() string { return filepath.Join(txn.dir, "originals") }

func (txn *Transaction) loadJournal() (transactionJournal, bool, error) {
	var journal transactionJournal
	raw, err := os.ReadFile(filepath.Join(txn.dir, transactionJournalName))
	if errors.Is(err, os.ErrNotExist) {
		return journal, false, nil
	}
	if err != nil {
		return journal, false, err
	}
	if err := decodeStrict(raw, &journal); err != nil {
		return journal, true, err
	}
	if err := validateJournal(journal); err != nil {
		return journal, true, err
	}
	return journal, true, nil
}

func decodeStrict(raw []byte, out any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(out); err != nil {
		return err
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return ErrInvalidManifest
	}
	return nil
}

func (txn *Transaction) saveJournal(journal transactionJournal) error {
	raw, err := json.Marshal(journal)
	if err != nil {
		return err
	}
	if err := writeAtomicJSONOrText(txn.dir, transactionJournalName, raw, 0o600); err != nil {
		return err
	}
	return nil
}

func (txn *Transaction) addRoots(roots map[string]string) error {
	txn.targets.roots = maps.Clone(roots)
	identities, err := txn.rootIdentities()
	if err != nil {
		return err
	}
	txn.journal.Roots = identities
	return nil
}

// canonicalChanges gives each target one name, whatever root ID, linked folder or spelling a change
// reaches it by, so a file has one before-image. Two different changes to one target are refused.
func (txn *Transaction) canonicalChanges(changes []PlannedChange) ([]PlannedChange, *targetNames, error) {
	plan := newTargetPlan(txn.targets)
	if err := plan.placeAll(changes); err != nil {
		return nil, nil, err
	}
	shared := plan.sharedTargets()
	respelled := plan.respellings()
	placed := plan.changes()
	if plan.names.unknown != nil {
		return nil, nil, plan.names.unknown
	}
	if len(shared) > 0 {
		return nil, nil, fmt.Errorf("%w: %s and %s", ErrSharedTarget, pathKey(shared[0].First), pathKey(shared[0].Second))
	}
	for _, path := range respelled {
		txn.respelled[path] = true
	}
	txn.requested = make(map[layeredfs.QualifiedPath]placedChange, len(plan.placed))
	for _, placement := range plan.placed {
		txn.requested[placement.change.Path] = placement
	}
	return placed, plan.names, nil
}
