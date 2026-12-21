package shell

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/howl/internal/admit"
	"github.com/lycaon/lycaon/internal/howl/schema"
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
)

// ErrReviewPending is wrapped by WriteGate when a destructive write challenge
// has been posted and is awaiting human review rather than explicitly denied.
var ErrReviewPending = errors.New("write review pending")

// ReviewDecisionKind records the typed review decision for a staged commit.
type ReviewDecisionKind string

const (
	ReviewDecisionRequired    ReviewDecisionKind = "required"
	ReviewDecisionPending     ReviewDecisionKind = "pending"
	ReviewDecisionDenied      ReviewDecisionKind = "denied"
	ReviewDecisionGranted     ReviewDecisionKind = "granted"
	ReviewDecisionUnnecessary ReviewDecisionKind = "unnecessary"
)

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

// ReviewFileEffect is the screened, review-safe projection of one file effect.
type ReviewFileEffect struct {
	Op       string `json:"op"`
	RootID   string `json:"root_id,omitempty"`
	Path     string `json:"path"`
	OldPath  string `json:"old_path,omitempty"`
	Bytes    int    `json:"bytes,omitempty"`
	Screened bool   `json:"screened,omitempty"`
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
	RootID             string              `json:"root_id"`
	BaseGeneration     int64               `json:"base_generation"`
	InvocationBases    map[string]int64    `json:"invocation_bases,omitempty"`
	Objects            []string            `json:"objects,omitempty"`
	Effects            map[string]string   `json:"effects,omitempty"`
	PriorRows          map[string]int64    `json:"prior_rows,omitempty"`
	ResultingRows      map[string]int64    `json:"resulting_rows,omitempty"`
	Destructive        bool                `json:"destructive,omitempty"`
	Digest             string              `json:"digest"`
	Sample             []ReviewSampleTable `json:"sample,omitempty"`
	FileEffects        []ReviewFileEffect  `json:"file_effects,omitempty"`
	ScreenedCount      int                 `json:"screened_count,omitempty"`
	CheckpointReserved bool                `json:"checkpoint_reserved,omitempty"`
	Decision           ReviewDecisionKind  `json:"decision,omitempty"`
}

// IsExcludedRequestTable reports whether name is a typed request relation that
// applies at its own commit outside staged change sets and review digests.
// The authoritative list of declared intent tables lives in howl/schema.
func IsExcludedRequestTable(name string) bool {
	return schema.IsIntentTable(name)
}

var defaultScreenKey = sync.OnceValue(func() []byte {
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	return key
})

func effectiveScreenKey(key []byte) []byte {
	if len(key) > 0 {
		return key
	}
	return defaultScreenKey()
}

func keyedHashHex(key, raw []byte) string {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write(raw)
	return hex.EncodeToString(mac.Sum(nil))
}

type digestAtom struct {
	Kind      string `json:"k"`
	Value     any    `json:"v,omitempty"`
	KeyedHash string `json:"h,omitempty"`
}

func screenTextAtom(raw string, screen func(string) (string, int), key []byte) (display string, atom digestAtom, redacted int) {
	if screen != nil {
		screened, n := screen(raw)
		if n > 0 {
			return screened, digestAtom{
				Kind:      "screened_text",
				Value:     screened,
				KeyedHash: keyedHashHex(key, []byte(raw)),
			}, n
		}
	}
	return raw, digestAtom{Kind: "text", Value: raw}, 0
}

func screenBytesAtom(raw []byte, screen func(string) (string, int), key []byte) (display any, atom digestAtom, redacted int) {
	if screen != nil && len(raw) > 0 {
		screened, n := screen(string(raw))
		if n > 0 {
			return screened, digestAtom{
				Kind:      "screened_blob",
				Value:     screened,
				KeyedHash: keyedHashHex(key, raw),
			}, n
		}
	}
	sum := sha256.Sum256(raw)
	return fmt.Sprintf("<blob:%d>", len(raw)), digestAtom{
		Kind:      "blob",
		Value:     len(raw),
		KeyedHash: hex.EncodeToString(sum[:]),
	}, 0
}

func screenCellValue(v any, screen func(string) (string, int), key []byte) (display any, atom digestAtom, redacted int) {
	switch x := v.(type) {
	case nil:
		return nil, digestAtom{Kind: "null"}, 0
	case int64:
		return x, digestAtom{Kind: "int", Value: x}, 0
	case float64:
		return x, digestAtom{Kind: "float", Value: x}, 0
	case string:
		return screenTextAtom(x, screen, key)
	case []byte:
		return screenBytesAtom(x, screen, key)
	default:
		s := fmt.Sprint(x)
		return screenTextAtom(s, screen, key)
	}
}

func estimateValueBytes(v any) int64 {
	switch x := v.(type) {
	case string:
		return int64(len(x)) + 32
	case []byte:
		return int64(len(x)) + 32
	default:
		return 32
	}
}

func boundSampleDisplay(v any) (any, bool) {
	s, ok := v.(string)
	if !ok || len(s) <= ReviewSampleMaxCellBytes {
		return v, false
	}
	const suffix = "...[truncated]"
	cut := ReviewSampleMaxCellBytes - len(suffix)
	if cut < 0 {
		cut = 0
	}
	return s[:cut] + suffix, true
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

// observableRowIDAlias mirrors image.go's storedColumns alias selection so the
// staged review digest binds the exact observable rowid identity copied at
// import time, distinguishing genuine WITHOUT ROWID tables from tables whose
// rowid aliases are all shadowed by user columns.
func observableRowIDAlias(ti tableInfo) (alias string, shadowed bool) {
	if ti.WithoutRowID {
		return "", false
	}
	used := make(map[string]bool, len(ti.Columns))
	for _, col := range ti.Columns {
		used[admit.Fold(col.Name)] = true
	}
	for _, id := range []string{"rowid", "_rowid_", "oid"} {
		if !used[id] {
			return id, false
		}
	}
	return "", true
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
	for _, fe := range r.FileEffects {
		total += int64(len(fe.Op)+len(fe.RootID)+len(fe.Path)+len(fe.OldPath))*6 + 96
	}
	return total
}

func writeHashStr(h hash.Hash, tag, s string) {
	var buf [32]byte
	_, _ = io.WriteString(h, tag)
	_, _ = h.Write([]byte{':'})
	_, _ = h.Write(strconv.AppendInt(buf[:0], int64(len(s)), 10))
	_, _ = h.Write([]byte{':'})
	_, _ = io.WriteString(h, s)
	_, _ = h.Write([]byte{'\n'})
}

func writeHashInt(h hash.Hash, tag string, v int64) {
	var buf [32]byte
	_, _ = io.WriteString(h, tag)
	_, _ = h.Write([]byte{':'})
	_, _ = h.Write(strconv.AppendInt(buf[:0], v, 10))
	_, _ = h.Write([]byte{'\n'})
}

func writeHashBool(h hash.Hash, tag string, v bool) {
	if v {
		_, _ = io.WriteString(h, tag+":1\n")
		return
	}
	_, _ = io.WriteString(h, tag+":0\n")
}

func writeStreamAtom(h hash.Hash, atom digestAtom) {
	var buf [64]byte
	_, _ = io.WriteString(h, atom.Kind)
	_, _ = h.Write([]byte{':'})
	switch v := atom.Value.(type) {
	case nil:
	case int64:
		_, _ = h.Write(strconv.AppendInt(buf[:0], v, 10))
	case int:
		_, _ = h.Write(strconv.AppendInt(buf[:0], int64(v), 10))
	case float64:
		_, _ = h.Write(strconv.AppendFloat(buf[:0], v, 'g', -1, 64))
	case string:
		_, _ = h.Write(strconv.AppendInt(buf[:0], int64(len(v)), 10))
		_, _ = h.Write([]byte{':'})
		_, _ = io.WriteString(h, v)
	}
	if atom.KeyedHash != "" {
		_, _ = h.Write([]byte{'#'})
		_, _ = io.WriteString(h, atom.KeyedHash)
	}
	_, _ = h.Write([]byte{'\n'})
}

func queryMaxRowBytes(ctx context.Context, c *sql.Conn, tableName string, selectExprs []string) (int64, error) {
	parts := make([]string, len(selectExprs))
	for i, expr := range selectExprs {
		parts[i] = "COALESCE(length(CAST(" + expr + " AS BLOB)),0)"
	}
	// #nosec G202 -- quote escapes verified table name; selectExprs are quoted verified columns.
	q := "SELECT COALESCE(MAX(" + strings.Join(parts, "+") + "), 0) FROM main." + quote(tableName)
	var maxBytes int64
	if err := c.QueryRowContext(ctx, q).Scan(&maxBytes); err != nil {
		return 0, err
	}
	return maxBytes, nil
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

func streamHashHeader(h hash.Hash, in *stagedInspect, summary *StagedChangeSummary, invBases map[string]int64, invDigests map[string]string) {
	writeHashStr(h, "root_id", summary.RootID)
	writeHashInt(h, "base_gen", summary.BaseGeneration)
	writeHashBool(h, "destructive", summary.Destructive)
	for _, k := range slices.Sorted(maps.Keys(invBases)) {
		writeHashStr(h, "inv_base_k", k)
		writeHashInt(h, "inv_base_v", invBases[k])
	}
	for _, k := range slices.Sorted(maps.Keys(invDigests)) {
		writeHashStr(h, "inv_dig_k", k)
		writeHashStr(h, "inv_dig_v", invDigests[k])
	}
	for _, k := range slices.Sorted(maps.Keys(summary.PriorRows)) {
		writeHashStr(h, "prior_k", k)
		writeHashInt(h, "prior_v", summary.PriorRows[k])
	}
	for _, k := range slices.Sorted(maps.Keys(summary.ResultingRows)) {
		writeHashStr(h, "res_k", k)
		writeHashInt(h, "res_v", summary.ResultingRows[k])
	}
	for _, k := range slices.Sorted(maps.Keys(summary.Recreated)) {
		writeHashStr(h, "rec_k", k)
		writeHashBool(h, "rec_v", summary.Recreated[k])
	}
	all := make(map[string]bool, len(in.destObjs)+len(in.stagedObjs))
	for k := range in.destObjs {
		all[k] = true
	}
	for k := range in.stagedObjs {
		all[k] = true
	}
	for _, k := range slices.Sorted(maps.Keys(all)) {
		do, inDest := in.destObjs[k]
		so, inStaged := in.stagedObjs[k]
		name, tbl, typ := so.Name, so.TblName, so.Type
		if !inStaged {
			name, tbl, typ = do.Name, do.TblName, do.Type
		}
		if IsExcludedRequestTable(name) || IsExcludedRequestTable(tbl) {
			continue
		}
		if inDest && inStaged && do.SQL == so.SQL && !in.droppedTables[admit.Fold(name)] {
			continue
		}
		writeHashStr(h, "schema_type", typ)
		writeHashStr(h, "schema_name", name)
		writeHashStr(h, "schema_tbl", tbl)
		writeHashStr(h, "schema_dest", do.SQL)
		writeHashStr(h, "schema_staged", so.SQL)
	}
	for _, name := range slices.Sorted(maps.Keys(in.stagedSeq)) {
		if IsExcludedRequestTable(name) {
			continue
		}
		writeHashStr(h, "seq_k", name)
		writeHashInt(h, "seq_v", in.stagedSeq[name])
	}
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

	remainingSampleBytes := int64(ReviewSampleMaxBytes)
	samples, rowScreened, err := streamDigestRowsAndSamples(ctx, in, h, screen, key, budget, hold, &remainingSampleBytes, summary.RootID)
	if err != nil {
		return nil, err
	}
	screenedTotal += rowScreened

	reviewFiles, fileScreened, err := streamHashFiles(ctx, h, req.FileEffects, screen, key, budget, hold, summary.RootID)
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
		FileEffects:     reviewFiles,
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

// streamDigestRowsAndSamples streams every row of every changed table directly
// into h without materializing the full table in memory, keeping only the
// bounded ReviewSampleLimit preview and charging working memory to budget.
func streamDigestRowsAndSamples(
	ctx context.Context,
	in *stagedInspect,
	h hash.Hash,
	screen func(string) (string, int),
	key []byte,
	budget relation.Budget,
	hold *budgetHold,
	remainingSampleBytes *int64,
	rootID string,
) ([]ReviewSampleTable, int, error) {
	var samples []ReviewSampleTable
	totalScreened := 0

	for _, fold := range slices.Sorted(maps.Keys(in.stagedTables)) {
		if !in.changedTables[fold] {
			continue
		}
		ti := in.stagedTables[fold]
		if IsExcludedRequestTable(ti.Name) {
			continue
		}
		sample, screened, err := streamTableDigest(ctx, in.staged, ti, h, screen, key, budget, hold, remainingSampleBytes, rootID)
		if err != nil {
			return nil, 0, err
		}
		totalScreened += screened
		samples = append(samples, sample)
	}
	return samples, totalScreened, nil
}

func tableDigestQuery(ti tableInfo, selectExprs []string) (rowIDMode, rowIDAlias, query string) {
	rowIDAlias, rowIDShadowed := observableRowIDAlias(ti)
	rowIDMode = "rowid"
	switch {
	case ti.WithoutRowID:
		rowIDMode = "without_rowid"
	case rowIDShadowed:
		rowIDMode = "shadowed"
	}

	var orderBy string
	switch {
	case rowIDAlias != "":
		orderBy = rowIDAlias
	case len(ti.PKColumns) > 0:
		pks := slices.Clone(ti.PKColumns)
		slices.SortFunc(pks, func(a, b columnInfo) int { return a.PK - b.PK })
		parts := make([]string, len(pks))
		for i, pk := range pks {
			parts[i] = quote(pk.Name)
		}
		orderBy = strings.Join(parts, ",")
	default:
		orderBy = strings.Join(selectExprs, ",")
	}
	selectList := strings.Join(selectExprs, ",")
	if rowIDAlias != "" {
		selectList = "+" + rowIDAlias + "," + selectList
	}
	// #nosec G202 -- quote escapes verified table and column names; rowIDAlias is a fixed SQLite alias.
	query = "SELECT " + selectList + " FROM main." + quote(ti.Name) + " ORDER BY " + orderBy
	return rowIDMode, rowIDAlias, query
}

func streamTableDigest(
	ctx context.Context,
	c *sql.Conn,
	ti tableInfo,
	h hash.Hash,
	screen func(string) (string, int),
	key []byte,
	budget relation.Budget,
	hold *budgetHold,
	remainingSampleBytes *int64,
	rootID string,
) (ReviewSampleTable, int, error) {
	var colNames, selectExprs []string
	for _, col := range ti.Columns {
		if col.Hidden != 0 {
			continue
		}
		colNames = append(colNames, col.Name)
		selectExprs = append(selectExprs, quote(col.Name))
	}
	sample := ReviewSampleTable{Table: ti.Name, Columns: colNames}
	if len(colNames) == 0 {
		return sample, 0, nil
	}

	rowIDMode, rowIDAlias, q := tableDigestQuery(ti, selectExprs)
	includeRowID := rowIDAlias != ""
	writeHashStr(h, "table_name", ti.Name)
	writeHashStr(h, "table_rowid_mode", rowIDMode)
	writeHashStr(h, "table_rowid_alias", rowIDAlias)
	for _, col := range colNames {
		writeHashStr(h, "table_col", col)
	}

	// Account shape-based per-column overhead (vals, ptrs, driver slots,
	// reusable displayRow scratch) plus simultaneous driver/Go row copies and
	// optional screening/conversion scratch BEFORE allocating scan slices or
	// materializing any row from SQLite.
	scanCount := len(colNames)
	if includeRowID {
		scanCount++
	}
	maxRowBytes, err := queryMaxRowBytes(ctx, c, ti.Name, selectExprs)
	if err != nil {
		return sample, 0, err
	}
	shapeRowBytes := int64(256) + int64(scanCount)*128
	peakRowWork := shapeRowBytes + maxRowBytes*2 // driver row buffer + Go scanned values
	if screen != nil {
		// Add explicit blob->string/string->bytes conversion + screened output copy.
		peakRowWork += maxRowBytes + maxRowBytes + 1024
	}
	if budget != nil {
		releaseWork, err := budget.Reserve(ctx, rootID, peakRowWork)
		if err != nil {
			return sample, 0, fail(BudgetExceeded, "staged review memory limit exceeded")
		}
		defer releaseWork()
	}

	rows, err := c.QueryContext(ctx, q)
	if err != nil {
		return sample, 0, err
	}
	defer func() { _ = rows.Close() }()

	vals := make([]any, scanCount)
	ptrs := make([]any, scanCount)
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	scratchDisplay := make([]any, len(colNames))

	var rowCount int64
	var numBuf [64]byte
	totalScreened := 0
	sampleExhausted := false
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			return sample, 0, err
		}
		offset := 0
		if includeRowID {
			_, _ = io.WriteString(h, "row:id:")
			switch idv := vals[0].(type) {
			case int64:
				_, _ = h.Write(strconv.AppendInt(numBuf[:0], idv, 10))
			default:
				_, _ = io.WriteString(h, fmt.Sprint(idv))
			}
			_, _ = h.Write([]byte{'\n'})
			offset = 1
		} else {
			_, _ = io.WriteString(h, "row:\n")
		}
		wantSample := rowCount < ReviewSampleLimit && !sampleExhausted
		displayBytes := int64(64) + int64(len(colNames))*32
		for j := range colNames {
			disp, atom, n := screenCellValue(vals[offset+j], screen, key)
			writeStreamAtom(h, atom)
			totalScreened += n
			if wantSample {
				bounded, cellTrunc := boundSampleDisplay(disp)
				if cellTrunc {
					sample.Truncated = true
				}
				scratchDisplay[j] = bounded
				displayBytes += estimateValueBytes(bounded)
			}
		}
		if wantSample {
			if remainingSampleBytes != nil && displayBytes > *remainingSampleBytes {
				sampleExhausted = true
				sample.Truncated = true
			} else if err := hold.reserve(ctx, displayBytes); err != nil {
				return sample, 0, err
			} else {
				if remainingSampleBytes != nil {
					*remainingSampleBytes -= displayBytes
				}
				sample.Rows = append(sample.Rows, slices.Clone(scratchDisplay))
			}
		}
		rowCount++
	}
	if err := rows.Err(); err != nil {
		return sample, 0, err
	}
	sample.TotalRows = rowCount
	sample.SampledRows = len(sample.Rows)
	if rowCount > int64(len(sample.Rows)) {
		sample.Truncated = true
	}
	return sample, totalScreened, nil
}

func streamHashFiles(
	ctx context.Context,
	h hash.Hash,
	files []StagedFileEffect,
	screen func(string) (string, int),
	key []byte,
	budget relation.Budget,
	hold *budgetHold,
	rootID string,
) ([]ReviewFileEffect, int, error) {
	if len(files) == 0 {
		return nil, 0, nil
	}
	workBytes := 128 + int64(len(files))*128
	for _, f := range files {
		entryBytes := int64(len(f.Op) + len(f.RootID) + len(f.Path) + len(f.OldPath) + len(f.ExpectedRevision) + len(f.Content))
		workBytes += entryBytes
		if screen != nil {
			workBytes += entryBytes*2 + 256
		}
	}
	if budget != nil {
		relWork, err := budget.Reserve(ctx, rootID, workBytes)
		if err != nil {
			return nil, 0, fail(BudgetExceeded, "staged review file memory limit exceeded")
		}
		defer relWork()
	}

	sorted := slices.Clone(files)
	slices.SortFunc(sorted, func(a, b StagedFileEffect) int {
		return slices.Compare([]string{a.RootID, a.Path, a.Op, a.OldPath}, []string{b.RootID, b.Path, b.Op, b.OldPath})
	})
	reviews := make([]ReviewFileEffect, 0, len(sorted))
	totalScreened := 0
	for _, f := range sorted {
		dispPath, pathAtom, n1 := screenTextAtom(f.Path, screen, key)
		var dispOld string
		var oldAtom digestAtom
		var n2 int
		if f.OldPath != "" {
			dispOld, oldAtom, n2 = screenTextAtom(f.OldPath, screen, key)
		}
		_, contentAtom, n3 := screenBytesAtom(f.Content, screen, key)
		screened := n1 + n2 + n3
		totalScreened += screened
		writeHashStr(h, "file_op", f.Op)
		writeHashStr(h, "file_root", f.RootID)
		writeStreamAtom(h, pathAtom)
		writeStreamAtom(h, oldAtom)
		writeStreamAtom(h, contentAtom)
		writeHashStr(h, "file_rev", f.ExpectedRevision)
		rf := ReviewFileEffect{
			Op:       f.Op,
			RootID:   f.RootID,
			Path:     dispPath,
			OldPath:  dispOld,
			Bytes:    len(f.Content),
			Screened: screened > 0,
		}
		retained := int64(96 + len(rf.Op) + len(rf.RootID) + len(rf.Path) + len(rf.OldPath))
		if err := hold.reserve(ctx, retained); err != nil {
			return nil, 0, err
		}
		reviews = append(reviews, rf)
	}
	return reviews, totalScreened, nil
}

// reserveDestructiveCheckpoint verifies and retains checkpoint capacity before
// requesting approval for a destructive staged change set, refusing early when
// the checkpoint will not fit in the root image or session budget. The caller
// owns the returned release function and must hold it until commit or discharge.
func reserveDestructiveCheckpoint(ctx context.Context, s *session, summary *StagedChangeSummary) (func(), error) {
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
		summary.Review.CheckpointReserved = true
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
	summary.Review.CheckpointReserved = true
	return release, nil
}

func estimateTableCheckpointBytes(ctx context.Context, c *sql.Conn, tableName string) (int64, error) {
	cols, err := storedColumns(ctx, c, tableName)
	if err != nil {
		return 0, err
	}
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
