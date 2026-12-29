package sourcecatalog

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/testutil"
)

func rangeItem(key string, weight int64) pagedview.RangeItem[TreeItem] {
	return pagedview.RangeItem[TreeItem]{Key: key, Value: TreeItem{Path: key}, Weight: weight}
}

func TestRangePagesCommitAndRollback(t *testing.T) {
	ctx := context.Background()
	db, err := openTreeDB(ctx, filepath.Join(t.TempDir(), "ranges.db"))
	testutil.FailErr(t, "open index", err)
	defer func() { _ = db.Close() }()
	_, err = db.ExecContext(ctx, rangeSchema)
	testutil.FailErr(t, "create schema", err)

	tx, err := db.BeginTx(ctx, nil)
	testutil.FailErr(t, "begin publication", err)
	pages := newRangeWriter(tx, pagedview.NewCache[uint64, pagedview.RangePage[TreeItem]](128, 2<<20))
	index, _, err := pages.Open(ctx, "view", "directory")
	testutil.FailErr(t, "open ranges", err)
	for i := range 500 {
		testutil.FailErr(t, "index directory", index.Set(ctx, rangeItem(fmt.Sprintf("%05d", i), 100)))
	}
	testutil.FailErr(t, "save root", pages.Save(ctx, "view", "directory", index, DirectoryState{Listed: true, Complete: true}))
	testutil.FailErr(t, "commit publication", tx.Commit())

	tx, err = db.BeginTx(ctx, nil)
	testutil.FailErr(t, "begin canceled update", err)
	pages = newRangeWriter(tx, nil)
	index, _, err = pages.Open(ctx, "view", "directory")
	testutil.FailErr(t, "reopen ranges", err)
	testutil.FailErr(t, "change weight", index.Set(ctx, rangeItem("00000", 1)))
	testutil.FailErr(t, "save canceled root", pages.Save(ctx, "view", "directory", index, DirectoryState{Listed: true}))
	testutil.FailErr(t, "rollback publication", tx.Rollback())

	index, state, err := newRangeReader(db, nil).Open(ctx, "view", "directory")
	testutil.FailErr(t, "read committed root", err)
	item, offset, err := index.Select(ctx, 49999)
	testutil.FailErr(t, "select last row", err)
	if item.Value.Path != "00499" || offset != 99 || !state.Complete {
		t.Fatalf("rollback changed visible coordinates: %+v %d %+v", item, offset, state)
	}
}

func TestRangePagesKeepProjectionScopesIndependent(t *testing.T) {
	ctx := context.Background()
	db, err := openTreeDB(ctx, filepath.Join(t.TempDir(), "ranges.db"))
	testutil.FailErr(t, "open index", err)
	defer func() { _ = db.Close() }()
	_, err = db.ExecContext(ctx, rangeSchema)
	testutil.FailErr(t, "create schema", err)
	for _, scope := range []string{"review-a", "review-b"} {
		tx, beginErr := db.BeginTx(ctx, nil)
		testutil.FailErr(t, "begin scoped publication", beginErr)
		pages := newRangeWriter(tx, nil)
		index, _, openErr := pages.Open(ctx, scope, ".")
		testutil.FailErr(t, "open scoped root", openErr)
		testutil.FailErr(t, "write scoped row", index.Set(ctx, rangeItem(scope, 1)))
		testutil.FailErr(t, "save scoped root", pages.Save(ctx, scope, ".", index, DirectoryState{Listed: true, Complete: true}))
		testutil.FailErr(t, "commit scoped publication", tx.Commit())
	}
	if _, err := db.ExecContext(ctx, "DELETE FROM range_pages WHERE scope=?", "review-a"); err != nil {
		t.Fatalf("delete first scope pages: %v", err)
	}
	if _, err := db.ExecContext(ctx, "DELETE FROM range_roots WHERE scope=?", "review-a"); err != nil {
		t.Fatalf("delete first scope roots: %v", err)
	}
	index, state, err := newRangeReader(db, nil).Open(ctx, "review-b", ".")
	testutil.FailErr(t, "open surviving scope", err)
	item, err := index.SelectItem(ctx, 0)
	testutil.FailErr(t, "read surviving scope", err)
	if item.Value.Path != "review-b" || !state.Complete {
		t.Fatalf("surviving scope item=%+v state=%+v", item, state)
	}
}

func TestRangePageEncoding(t *testing.T) {
	fingerprint := pagedview.FingerprintOf([]byte("visible rows"))
	baseline := pagedview.FingerprintOf([]byte("closed rows"))
	for _, page := range []pagedview.RangePage[TreeItem]{
		{},
		{Items: []pagedview.RangeItem[TreeItem]{{Key: "0café\x00Café", Value: TreeItem{Path: "nested/日本語", Symlink: true, Sequence: math.MaxInt64}, Weight: math.MaxInt64, Unresolved: math.MaxInt64, Fingerprint: fingerprint, BaselineFingerprint: baseline}}},
		{Items: []pagedview.RangeItem[TreeItem]{{Key: "shared", Value: TreeItem{Path: "shared"}, Weight: 1, Fingerprint: fingerprint, BaselineFingerprint: fingerprint}}},
		{Items: []pagedview.RangeItem[TreeItem]{
			{Key: "a", Value: TreeItem{Path: "parent/日本語/a"}, Weight: 1},
			{Key: "b", Value: TreeItem{Path: "parent/日本語/b"}, Weight: 1},
		}},
		{Items: []pagedview.RangeItem[TreeItem]{
			{Key: "a", Value: TreeItem{Path: "left/a"}, Weight: 1},
			{Key: "b", Value: TreeItem{Path: "right/b"}, Weight: 1},
		}},
		{Children: []pagedview.Branch{{Key: "branch", Page: math.MaxUint64, Count: 500, Weight: 50_000, Unresolved: 37, Fingerprint: fingerprint, BaselineFingerprint: baseline}}},
		{Children: []pagedview.Branch{{Key: "shared", Page: 1, Count: 1, Weight: 1, Fingerprint: fingerprint, BaselineFingerprint: fingerprint}}},
	} {
		body, err := encodeRangePage(page)
		testutil.FailErr(t, "encode range page", err)
		decoded, err := decodeRangePage(body)
		testutil.FailErr(t, "decode range page", err)
		if !reflect.DeepEqual(page, decoded) {
			t.Fatalf("page changed: got %+v, want %+v", decoded, page)
		}
		for end := range len(body) {
			if _, err := decodeRangePage(body[:end]); err == nil {
				t.Fatalf("accepted truncated page at %d of %d bytes", end, len(body))
			}
		}
		if _, err := decodeRangePage(append(body, 0)); err == nil {
			t.Fatal("accepted trailing page data")
		}
	}
}

func TestRangePageEncodingSharesEqualBaselineFingerprint(t *testing.T) {
	fingerprint := pagedview.FingerprintOf([]byte("same"))
	distinct := pagedview.FingerprintOf([]byte("different"))
	shared, err := encodeRangePage(pagedview.RangePage[TreeItem]{Items: []pagedview.RangeItem[TreeItem]{{
		Key: "file", Value: TreeItem{Path: "file"}, Weight: 1, Fingerprint: fingerprint, BaselineFingerprint: fingerprint,
	}}})
	testutil.FailErr(t, "encode shared baseline", err)
	separate, err := encodeRangePage(pagedview.RangePage[TreeItem]{Items: []pagedview.RangeItem[TreeItem]{{
		Key: "file", Value: TreeItem{Path: "file"}, Weight: 1, Fingerprint: fingerprint, BaselineFingerprint: distinct,
	}}})
	testutil.FailErr(t, "encode distinct baseline", err)
	if got := len(separate) - len(shared); got != len(fingerprint) {
		t.Fatalf("shared baseline saved %d bytes, want %d", got, len(fingerprint))
	}
	decoded, err := decodeRangePage(shared)
	testutil.FailErr(t, "decode shared baseline", err)
	if decoded.Items[0].BaselineFingerprint != fingerprint {
		t.Fatal("shared baseline fingerprint was not restored")
	}

	corrupt := append([]byte(nil), shared...)
	position := bytes.Index(corrupt, fingerprint[:])
	if position < 0 || position+len(fingerprint) >= len(corrupt) {
		t.Fatal("encoded fingerprint missing")
	}
	corrupt[position+len(fingerprint)] = 0x80
	if _, err := decodeRangePage(corrupt); err == nil {
		t.Fatal("accepted unknown range measure flags")
	}
}

func FuzzRangePageEncoding(f *testing.F) {
	page := pagedview.RangePage[TreeItem]{Items: []pagedview.RangeItem[TreeItem]{{Key: "file", Value: TreeItem{Path: "src/file"}, Weight: 1}}}
	body, err := encodeRangePage(page)
	if err != nil {
		f.Fatalf("encode seed page: %v", err)
	}
	f.Add(body)
	f.Add([]byte{255, 255, 255})
	f.Fuzz(func(t *testing.T, body []byte) {
		page, err := decodeRangePage(body)
		if err != nil {
			return
		}
		encoded, err := encodeRangePage(page)
		testutil.FailErr(t, "encode decoded page", err)
		again, err := decodeRangePage(encoded)
		testutil.FailErr(t, "decode encoded page", err)
		if !reflect.DeepEqual(page, again) {
			t.Fatal("range page changed after encoding")
		}
	})
}
