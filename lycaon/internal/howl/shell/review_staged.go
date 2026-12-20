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
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/howl/internal/admit"
)

// ReviewSampleLimit caps the number of rows per table shown in a staged review
// record. The approval digest always covers every normalized effect, never the
// capped sample.
const ReviewSampleLimit = 10

// ReviewDecisionKind records the typed review decision for a staged commit.
type ReviewDecisionKind string

const (
	ReviewDecisionApproved    ReviewDecisionKind = "approved"
	ReviewDecisionDenied      ReviewDecisionKind = "denied"
	ReviewDecisionNotRequired ReviewDecisionKind = "not_required"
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
// every normalized effect (schema, all rows, sqlite_sequence, file effects,
// and base generations of every root).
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
func IsExcludedRequestTable(name string) bool {
	switch admit.Fold(name) {
	case "rename_requests", "retarget_requests", "apply_requests":
		return true
	default:
		return false
	}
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

type digestSchemaEntry struct {
	Type      string `json:"type"`
	Name      string `json:"name"`
	TblName   string `json:"tbl_name"`
	DestDDL   string `json:"dest_ddl,omitempty"`
	StagedDDL string `json:"staged_ddl,omitempty"`
}

type digestTableRows struct {
	Table   string         `json:"table"`
	Columns []string       `json:"columns"`
	Rows    [][]digestAtom `json:"rows"`
}

type digestFileEntry struct {
	Op               string     `json:"op"`
	RootID           string     `json:"root_id,omitempty"`
	Path             digestAtom `json:"path"`
	OldPath          digestAtom `json:"old_path,omitempty"`
	Content          digestAtom `json:"content"`
	ExpectedRevision string     `json:"expected_revision,omitempty"`
}

type digestSeqEntry struct {
	Name string `json:"name"`
	Seq  int64  `json:"seq"`
}

func buildStagedReviewAndDigest(
	ctx context.Context,
	in *stagedInspect,
	summary *StagedChangeSummary,
	req PublishStagedRequest,
) error {
	key := effectiveScreenKey(req.ScreenKey)
	screen := req.Screen
	screenedTotal := 0

	schemaEntries := collectDigestSchema(in)
	tableDigests, samples, rowScreened, err := collectDigestRowsAndSamples(ctx, in, screen, key)
	if err != nil {
		return err
	}
	screenedTotal += rowScreened

	seqEntries := collectDigestSequences(in)
	fileDigests, reviewFiles, fileScreened := collectDigestFiles(req.FileEffects, screen, key)
	screenedTotal += fileScreened

	invBases := maps.Clone(req.InvocationBases)
	if invBases == nil {
		invBases = map[string]int64{}
	}
	if _, ok := invBases[summary.RootID]; !ok {
		invBases[summary.RootID] = summary.BaseGeneration
	}

	payload := struct {
		RootID          string              `json:"root_id"`
		BaseGeneration  int64               `json:"base_generation"`
		InvocationBases map[string]int64    `json:"invocation_bases"`
		Destructive     bool                `json:"destructive"`
		PriorRows       map[string]int64    `json:"prior_rows"`
		ResultingRows   map[string]int64    `json:"resulting_rows"`
		Recreated       map[string]bool     `json:"recreated"`
		Schema          []digestSchemaEntry `json:"schema"`
		Tables          []digestTableRows   `json:"tables"`
		Sequences       []digestSeqEntry    `json:"sequences"`
		Files           []digestFileEntry   `json:"files"`
	}{
		RootID:          summary.RootID,
		BaseGeneration:  summary.BaseGeneration,
		InvocationBases: invBases,
		Destructive:     summary.Destructive,
		PriorRows:       summary.PriorRows,
		ResultingRows:   summary.ResultingRows,
		Recreated:       summary.Recreated,
		Schema:          schemaEntries,
		Tables:          tableDigests,
		Sequences:       seqEntries,
		Files:           fileDigests,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(raw))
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
	return nil
}

func collectDigestSchema(in *stagedInspect) []digestSchemaEntry {
	all := map[string]bool{}
	for k := range in.destObjs {
		all[k] = true
	}
	for k := range in.stagedObjs {
		all[k] = true
	}
	var out []digestSchemaEntry
	for _, k := range slices.Sorted(maps.Keys(all)) {
		do, inDest := in.destObjs[k]
		so, inStaged := in.stagedObjs[k]
		name := so.Name
		tbl := so.TblName
		typ := so.Type
		if !inStaged {
			name, tbl, typ = do.Name, do.TblName, do.Type
		}
		if IsExcludedRequestTable(name) || IsExcludedRequestTable(tbl) {
			continue
		}
		if inDest && inStaged && do.SQL == so.SQL && !in.droppedTables[admit.Fold(name)] {
			continue
		}
		out = append(out, digestSchemaEntry{
			Type:      typ,
			Name:      name,
			TblName:   tbl,
			DestDDL:   do.SQL,
			StagedDDL: so.SQL,
		})
	}
	return out
}

func collectDigestRowsAndSamples(
	ctx context.Context,
	in *stagedInspect,
	screen func(string) (string, int),
	key []byte,
) ([]digestTableRows, []ReviewSampleTable, int, error) {
	var digests []digestTableRows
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
		cols, rows, err := readTableAllRows(ctx, in.staged, ti)
		if err != nil {
			return nil, nil, 0, err
		}
		dRows := make([][]digestAtom, 0, len(rows))
		sample := ReviewSampleTable{
			Table:     ti.Name,
			TotalRows: int64(len(rows)),
			Columns:   cols,
		}
		for i, row := range rows {
			atoms := make([]digestAtom, len(row))
			var displayRow []any
			if i < ReviewSampleLimit {
				displayRow = make([]any, len(row))
			}
			for j, cell := range row {
				disp, atom, n := screenCellValue(cell, screen, key)
				atoms[j] = atom
				totalScreened += n
				if displayRow != nil {
					displayRow[j] = disp
				}
			}
			dRows = append(dRows, atoms)
			if displayRow != nil {
				sample.Rows = append(sample.Rows, displayRow)
			}
		}
		sample.SampledRows = len(sample.Rows)
		sample.Truncated = len(rows) > ReviewSampleLimit
		digests = append(digests, digestTableRows{Table: ti.Name, Columns: cols, Rows: dRows})
		samples = append(samples, sample)
	}
	return digests, samples, totalScreened, nil
}

func readTableAllRows(ctx context.Context, c *sql.Conn, ti tableInfo) ([]string, [][]any, error) {
	var colNames, selectExprs []string
	for _, col := range ti.Columns {
		if col.Hidden != 0 {
			continue
		}
		colNames = append(colNames, col.Name)
		selectExprs = append(selectExprs, quote(col.Name))
	}
	if len(colNames) == 0 {
		return nil, nil, nil
	}
	orderBy := "rowid"
	if ti.WithoutRowID && len(ti.PKColumns) > 0 {
		pks := slices.Clone(ti.PKColumns)
		slices.SortFunc(pks, func(a, b columnInfo) int { return a.PK - b.PK })
		parts := make([]string, len(pks))
		for i, pk := range pks {
			parts[i] = quote(pk.Name)
		}
		orderBy = strings.Join(parts, ",")
	}
	// #nosec G202 -- quote escapes verified table and column names.
	q := "SELECT " + strings.Join(selectExprs, ",") + " FROM main." + quote(ti.Name) + " ORDER BY " + orderBy
	rows, err := c.QueryContext(ctx, q)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = rows.Close() }()
	var out [][]any
	for rows.Next() {
		vals := make([]any, len(colNames))
		ptrs := make([]any, len(colNames))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, nil, err
		}
		out = append(out, vals)
	}
	return colNames, out, rows.Err()
}

func collectDigestSequences(in *stagedInspect) []digestSeqEntry {
	var out []digestSeqEntry
	for _, name := range slices.Sorted(maps.Keys(in.stagedSeq)) {
		if IsExcludedRequestTable(name) {
			continue
		}
		out = append(out, digestSeqEntry{Name: name, Seq: in.stagedSeq[name]})
	}
	return out
}

func collectDigestFiles(
	files []StagedFileEffect,
	screen func(string) (string, int),
	key []byte,
) ([]digestFileEntry, []ReviewFileEffect, int) {
	if len(files) == 0 {
		return nil, nil, 0
	}
	sorted := slices.Clone(files)
	slices.SortFunc(sorted, func(a, b StagedFileEffect) int {
		return slices.Compare([]string{a.RootID, a.Path, a.Op, a.OldPath}, []string{b.RootID, b.Path, b.Op, b.OldPath})
	})
	digests := make([]digestFileEntry, 0, len(sorted))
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
		digests = append(digests, digestFileEntry{
			Op:               f.Op,
			RootID:           f.RootID,
			Path:             pathAtom,
			OldPath:          oldAtom,
			Content:          contentAtom,
			ExpectedRevision: f.ExpectedRevision,
		})
		reviews = append(reviews, ReviewFileEffect{
			Op:       f.Op,
			RootID:   f.RootID,
			Path:     dispPath,
			OldPath:  dispOld,
			Bytes:    len(f.Content),
			Screened: screened > 0,
		})
	}
	return digests, reviews, totalScreened
}

// reserveDestructiveCheckpoint verifies and reserves checkpoint capacity before
// requesting approval for a destructive staged change set, refusing early when
// the checkpoint will not fit in the root image or session budget.
func reserveDestructiveCheckpoint(ctx context.Context, s *session, summary *StagedChangeSummary) error {
	var needed int64
	for _, name := range summary.AllObjects() {
		if summary.PriorRows[name] == 0 {
			continue
		}
		est, err := estimateTableCheckpointBytes(ctx, s.store.c, name)
		if err != nil {
			return err
		}
		needed += est
	}
	if needed == 0 {
		summary.Review.CheckpointReserved = true
		return nil
	}
	var pageCount, pageSize int64
	if err := s.store.c.QueryRowContext(ctx, "PRAGMA main.page_count").Scan(&pageCount); err != nil {
		return err
	}
	if err := s.store.c.QueryRowContext(ctx, "PRAGMA main.page_size").Scan(&pageSize); err != nil {
		return err
	}
	if pageCount*pageSize+needed > ImageBytes {
		return fail(BudgetExceeded, "destructive checkpoint exceeds image limit")
	}
	release, err := s.store.in.Budget.Reserve(ctx, s.store.leases["main"].RootID, needed)
	if err != nil {
		return fail(BudgetExceeded, "destructive checkpoint exceeds budget")
	}
	release()
	summary.Review.CheckpointReserved = true
	return nil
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
