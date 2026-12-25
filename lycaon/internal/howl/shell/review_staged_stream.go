package shell

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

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

// observableRowIDAlias uses the alias storedColumns copies by, so the staged
// review digest binds the exact observable rowid identity copied at
// import time, distinguishing genuine WITHOUT ROWID tables from tables whose
// rowid aliases are all shadowed by user columns.
func observableRowIDAlias(ti tableInfo) (alias string, shadowed bool) {
	if ti.WithoutRowID {
		return "", false
	}
	used := make(map[string]bool, len(ti.Columns))
	for _, col := range ti.Columns {
		used[schema.Fold(col.Name)] = true
	}
	alias = rowIDAlias(used)
	return alias, alias == ""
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
		if schema.IsIntentTable(name) || schema.IsIntentTable(tbl) {
			continue
		}
		if inDest && inStaged && do.SQL == so.SQL && !in.droppedTables[schema.Fold(name)] {
			continue
		}
		writeHashStr(h, "schema_type", typ)
		writeHashStr(h, "schema_name", name)
		writeHashStr(h, "schema_tbl", tbl)
		writeHashStr(h, "schema_dest", do.SQL)
		writeHashStr(h, "schema_staged", so.SQL)
	}
	for _, name := range slices.Sorted(maps.Keys(in.stagedSeq)) {
		if schema.IsIntentTable(name) {
			continue
		}
		writeHashStr(h, "seq_k", name)
		writeHashInt(h, "seq_v", in.stagedSeq[name])
	}
}

// streamHashProofs binds the evidence each published object will carry.
func streamHashProofs(h hash.Hash, in *stagedInspect) error {
	for _, name := range in.publishedProofs() {
		raw, err := json.Marshal(approvalSources(in.stagedProofs[name].sources))
		if err != nil {
			return err
		}
		writeHashStr(h, "proof_name", name)
		writeHashStr(h, "proof", string(raw))
	}
	return nil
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
		if schema.IsIntentTable(ti.Name) {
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
	// Unary plus stops the driver from converting values by declared type.
	selectList := "+" + strings.Join(selectExprs, ",+")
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
	rootID string,
) error {
	if len(files) == 0 {
		return nil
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
			return fail(BudgetExceeded, "staged review file memory limit exceeded")
		}
		defer relWork()
	}

	sorted := slices.Clone(files)
	slices.SortFunc(sorted, func(a, b StagedFileEffect) int {
		return slices.Compare([]string{a.RootID, a.Path, a.Op, a.OldPath}, []string{b.RootID, b.Path, b.Op, b.OldPath})
	})
	for _, f := range sorted {
		_, pathAtom, _ := screenTextAtom(f.Path, screen, key)
		var oldAtom digestAtom
		if f.OldPath != "" {
			_, oldAtom, _ = screenTextAtom(f.OldPath, screen, key)
		}
		_, contentAtom, _ := screenBytesAtom(f.Content, screen, key)
		writeHashStr(h, "file_op", f.Op)
		writeHashStr(h, "file_root", f.RootID)
		writeStreamAtom(h, pathAtom)
		writeStreamAtom(h, oldAtom)
		writeStreamAtom(h, contentAtom)
		writeHashStr(h, "file_rev", f.ExpectedRevision)
	}
	return nil
}

// screenFileChanges returns what a person sees of the files. The texts share
// one limit; a change whose text does not fit keeps its sizes and hashes.
func screenFileChanges(
	ctx context.Context,
	changes []ReviewFileChange,
	screen func(string) (string, int),
	budget relation.Budget,
	hold *budgetHold,
	rootID string,
) ([]ReviewFileChange, int, error) {
	shown := make([]ReviewFileChange, 0, len(changes))
	remaining, hidden := int64(ReviewFilesMaxBytes), 0
	for _, change := range changes {
		if text := int64(len(change.Before) + len(change.After)); text > remaining {
			change.Before, change.After, change.Omitted = "", "", true
		} else {
			remaining -= text
		}
		if screen != nil {
			release := func() {}
			if budget != nil {
				var err error
				if release, err = budget.Reserve(ctx, rootID, change.textBytes()*2); err != nil {
					return nil, 0, fail(BudgetExceeded, "staged review file memory limit exceeded")
				}
			}
			for _, text := range []*string{&change.Path, &change.OldPath, &change.Before, &change.After} {
				var n int
				*text, n = screen(*text)
				hidden += n
			}
			release()
		}
		if err := hold.reserve(ctx, 256+change.textBytes()); err != nil {
			return nil, 0, err
		}
		shown = append(shown, change)
	}
	return shown, hidden, nil
}
