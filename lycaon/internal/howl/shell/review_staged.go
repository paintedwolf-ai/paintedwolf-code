package shell

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"strings"

	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// ReviewSampleLimit caps the number of rows per table shown in a staged review
// record. ReviewSampleMaxBytes and ReviewSampleMaxCellBytes bound retained
// sample memory across wide values and tables. The approval digest always
// covers every normalized effect, never the capped sample.
const (
	ReviewSampleLimit        = 10
	ReviewSampleMaxCellBytes = 4096
	ReviewSampleMaxBytes     = 64 << 10
	ReviewFilesMaxBytes      = 256 << 10
)

// ErrReviewPending is wrapped by WriteGate when a destructive write challenge
// has been posted and is awaiting human review rather than explicitly denied.
var ErrReviewPending = errors.New("write review pending")

// ErrReviewLimit is wrapped by WriteGate when a change touches more than one
// review can show. Nobody decided anything; the change has to be smaller.
var ErrReviewLimit = errors.New("change is too large to review")

// StagedFileEffect describes one file-overlay mutation bound into the
// invocation's staged change-set review digest.
type StagedFileEffect struct {
	Op               string `json:"op"`
	RootID           string `json:"root_id,omitempty"`
	Path             string `json:"path"`
	OldPath          string `json:"old_path,omitempty"`
	Content          []byte `json:"-"`
	ExpectedRevision string `json:"expected_revision,omitempty"`
}

// ReviewFileChange is what a person sees of one file change. Its text and
// paths are screened; its sizes and hashes identify the exact bytes.
type ReviewFileChange struct {
	Op           string `json:"op"`
	RootID       string `json:"root_id,omitempty"`
	Path         string `json:"path"`
	OldPath      string `json:"old_path,omitempty"`
	Before       string `json:"before,omitempty"`
	After        string `json:"after,omitempty"`
	BeforeSHA256 string `json:"before_sha256,omitempty"`
	AfterSHA256  string `json:"after_sha256,omitempty"`
	BeforeBytes  int64  `json:"before_bytes,omitempty"`
	AfterBytes   int64  `json:"after_bytes,omitempty"`
	// Omitted marks a text left out because the review shows only so much.
	Omitted bool   `json:"omitted,omitempty"`
	Note    string `json:"note,omitempty"`
}

func (c ReviewFileChange) textBytes() int64 {
	return int64(len(c.Op) + len(c.RootID) + len(c.Path) + len(c.OldPath) + len(c.Before) + len(c.After) + len(c.BeforeSHA256) + len(c.AfterSHA256) + len(c.Note))
}

// ReviewSampleTable holds a bounded, screened row preview for one table.
type ReviewSampleTable struct {
	Table       string   `json:"table"`
	TotalRows   int64    `json:"total_rows"`
	SampledRows int      `json:"sampled_rows"`
	Truncated   bool     `json:"truncated,omitempty"`
	Columns     []string `json:"columns,omitempty"`
	Rows        [][]any  `json:"rows,omitempty"`
}

// StagedReviewRecord is the command-shaped review record computed from an
// invocation's staged change set. All displayed text is screened; Digest binds
// every normalized effect (schema, all rows including rowid identity,
// sqlite_sequence, file effects, and verified base generations/digests of
// every root in the invocation).
type StagedReviewRecord struct {
	RootID          string              `json:"root_id"`
	BaseGeneration  int64               `json:"base_generation"`
	InvocationBases map[string]int64    `json:"invocation_bases,omitempty"`
	Objects         []string            `json:"objects,omitempty"`
	Effects         map[string]string   `json:"effects,omitempty"`
	PriorRows       map[string]int64    `json:"prior_rows,omitempty"`
	ResultingRows   map[string]int64    `json:"resulting_rows,omitempty"`
	Destructive     bool                `json:"destructive,omitempty"`
	Digest          string              `json:"digest"`
	Sample          []ReviewSampleTable `json:"sample,omitempty"`
	FileChanges     []ReviewFileChange  `json:"file_changes,omitempty"`
	ScreenedCount   int                 `json:"screened_count,omitempty"`
}

type budgetHold struct {
	budget   relation.Budget
	rootID   string
	releases []func()
}

func (b *budgetHold) reserve(ctx context.Context, bytes int64) error {
	if b == nil || b.budget == nil || bytes <= 0 {
		return nil
	}
	rel, err := b.budget.Reserve(ctx, b.rootID, bytes)
	if err != nil {
		return fail(BudgetExceeded, "staged review memory limit exceeded")
	}
	if rel != nil {
		b.releases = append(b.releases, rel)
	}
	return nil
}

func (b *budgetHold) releaseAll() {
	if b == nil {
		return
	}
	for i := len(b.releases) - 1; i >= 0; i-- {
		b.releases[i]()
	}
	b.releases = nil
}

type countingWriter struct{ n int64 }

func (c *countingWriter) Write(p []byte) (int, error) {
	c.n += int64(len(p))
	return len(p), nil
}

// estimateReviewJSONBytes returns a conservative upper bound on the JSON
// serialized size of r (accounting for worst-case \uXXXX string escaping on
// every key and string value) before any encoding buffer is allocated.
func estimateReviewJSONBytes(r StagedReviewRecord) int64 {
	total := 512 + int64(len(r.RootID)+len(r.Digest))*6
	for k := range r.InvocationBases {
		total += int64(len(k))*6 + 32
	}
	for _, o := range r.Objects {
		total += int64(len(o))*6 + 16
	}
	for k, v := range r.Effects {
		total += int64(len(k)+len(v))*6 + 16
	}
	for k := range r.PriorRows {
		total += int64(len(k))*6 + 32
	}
	for k := range r.ResultingRows {
		total += int64(len(k))*6 + 32
	}
	for _, s := range r.Sample {
		total += int64(len(s.Table))*6 + 128
		for _, col := range s.Columns {
			total += int64(len(col))*6 + 8
		}
		for _, row := range s.Rows {
			total += 16
			for _, cell := range row {
				if str, ok := cell.(string); ok {
					total += int64(len(str))*6 + 8
				} else {
					total += 40
				}
			}
		}
	}
	for _, change := range r.FileChanges {
		total += change.textBytes()*6 + 256
	}
	return total
}

func estimateHeaderMetaBytes(in *stagedInspect, summary *StagedChangeSummary, invBases map[string]int64, invDigests map[string]string) int64 {
	total := int64(256) + int64(len(summary.RootID))
	for k := range invBases {
		total += int64(len(k)) + 32
	}
	for k, v := range invDigests {
		total += int64(len(k)+len(v)) + 32
	}
	for k := range summary.PriorRows {
		total += int64(len(k)) + 32
	}
	for k := range summary.ResultingRows {
		total += int64(len(k)) + 32
	}
	for k := range summary.Recreated {
		total += int64(len(k)) + 24
	}
	for _, o := range in.destObjs {
		total += int64(len(o.Type)+len(o.Name)+len(o.TblName)+len(o.SQL)) + 64
	}
	for _, o := range in.stagedObjs {
		total += int64(len(o.Type)+len(o.Name)+len(o.TblName)+len(o.SQL)) + 64
	}
	for name := range in.stagedSeq {
		total += int64(len(name)) + 32
	}
	return total
}

func buildStagedReviewAndDigest(
	ctx context.Context,
	in *stagedInspect,
	summary *StagedChangeSummary,
	req PublishStagedRequest,
	budget relation.Budget,
) (func(), error) {
	hold := &budgetHold{budget: budget, rootID: summary.RootID}
	committed := false
	defer func() {
		if !committed {
			hold.releaseAll()
		}
	}()

	key := effectiveScreenKey(req.ScreenKey)
	screen := req.Screen
	screenedTotal := 0

	invBases := maps.Clone(req.InvocationBases)
	if invBases == nil {
		invBases = map[string]int64{}
	}
	if _, ok := invBases[summary.RootID]; !ok {
		invBases[summary.RootID] = summary.BaseGeneration
	}

	h := sha256.New()
	headerBytes := estimateHeaderMetaBytes(in, summary, invBases, req.InvocationRootDigests)
	if budget != nil {
		relHeader, err := budget.Reserve(ctx, summary.RootID, headerBytes)
		if err != nil {
			return nil, fail(BudgetExceeded, "staged review header memory limit exceeded")
		}
		streamHashHeader(h, in, summary, invBases, req.InvocationRootDigests)
		relHeader()
	} else {
		streamHashHeader(h, in, summary, invBases, req.InvocationRootDigests)
	}

	if err := streamHashProofs(h, in); err != nil {
		return nil, err
	}

	remainingSampleBytes := int64(ReviewSampleMaxBytes)
	samples, rowScreened, err := streamDigestRowsAndSamples(ctx, in, h, screen, key, budget, hold, &remainingSampleBytes, summary.RootID)
	if err != nil {
		return nil, err
	}
	screenedTotal += rowScreened

	if err := streamHashFiles(ctx, h, req.FileEffects, screen, key, budget, summary.RootID); err != nil {
		return nil, err
	}
	fileChanges, fileScreened, err := screenFileChanges(ctx, req.FileChanges, screen, budget, hold, summary.RootID)
	if err != nil {
		return nil, err
	}
	screenedTotal += fileScreened

	digest := hex.EncodeToString(h.Sum(nil))
	summary.Digest = digest

	effects := map[string]string{}
	for _, name := range summary.Created {
		effects[name] = "create"
	}
	for _, name := range summary.Changed {
		effects[name] = "update"
	}
	for _, name := range summary.Dropped {
		effects[name] = "drop"
	}
	summary.Review = StagedReviewRecord{
		RootID:          summary.RootID,
		BaseGeneration:  summary.BaseGeneration,
		InvocationBases: invBases,
		Objects:         summary.AllObjects(),
		Effects:         effects,
		PriorRows:       maps.Clone(summary.PriorRows),
		ResultingRows:   maps.Clone(summary.ResultingRows),
		Destructive:     summary.Destructive,
		Digest:          digest,
		Sample:          samples,
		FileChanges:     fileChanges,
		ScreenedCount:   screenedTotal,
	}
	estSerialized := estimateReviewJSONBytes(summary.Review)
	if budget != nil && estSerialized > 0 {
		peakRel, err := budget.Reserve(ctx, summary.RootID, estSerialized)
		if err != nil {
			return nil, fail(BudgetExceeded, "staged review serialized memory limit exceeded")
		}
		var counter countingWriter
		encErr := json.NewEncoder(&counter).Encode(summary.Review)
		peakRel()
		if encErr != nil {
			return nil, encErr
		}
		if err := hold.reserve(ctx, counter.n); err != nil {
			return nil, err
		}
	}
	committed = true
	return hold.releaseAll, nil
}

// reserveDestructiveCheckpoint verifies and retains checkpoint capacity before
// requesting approval for a destructive staged change set, refusing early when
// the checkpoint will not fit in the root image or session budget. The caller
// owns the returned release function and must hold it until commit or discharge.
func reserveDestructiveCheckpoint(ctx context.Context, s *session, summary StagedChangeSummary) (func(), error) {
	var needed int64
	for _, name := range summary.AllObjects() {
		if summary.PriorRows[name] == 0 {
			continue
		}
		est, err := estimateTableCheckpointBytes(ctx, s.store.c, name)
		if err != nil {
			return nil, err
		}
		needed += est
	}
	if needed == 0 {
		return func() {}, nil
	}
	var pageCount, pageSize int64
	if err := s.store.c.QueryRowContext(ctx, "PRAGMA main.page_count").Scan(&pageCount); err != nil {
		return nil, err
	}
	if err := s.store.c.QueryRowContext(ctx, "PRAGMA main.page_size").Scan(&pageSize); err != nil {
		return nil, err
	}
	if pageCount*pageSize+needed > ImageBytes {
		return nil, fail(BudgetExceeded, "destructive checkpoint exceeds image limit")
	}
	release, err := s.store.in.Budget.Reserve(ctx, s.store.leases["main"].RootID, needed)
	if err != nil {
		return nil, fail(BudgetExceeded, "destructive checkpoint exceeds budget")
	}
	return release, nil
}

func estimateTableCheckpointBytes(ctx context.Context, c *sql.Conn, tableName string) (int64, error) {
	stored, err := storedColumns(ctx, c, tableName)
	if err != nil {
		return 0, err
	}
	cols := stored.all()
	if len(cols) == 0 {
		return 4096, nil
	}
	parts := make([]string, len(cols))
	for i, col := range cols {
		parts[i] = "coalesce(length(cast(" + col + " as blob)),0)"
	}
	// #nosec G202 -- tableName and cols are verified against main.sqlite_schema.
	q := "SELECT coalesce(sum(" + strings.Join(parts, "+") + "+32), 0) FROM main." + quote(tableName)
	var bytes int64
	if err := c.QueryRowContext(ctx, q).Scan(&bytes); err != nil {
		return 0, err
	}
	if bytes < 4096 {
		return 4096, nil
	}
	return bytes, nil
}
