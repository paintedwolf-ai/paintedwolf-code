package queryengine

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"math"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/sqlshape"
)

const (
	encodingVersion byte = 1

	tagNull    byte = 0x00
	tagInteger byte = 0x01
	tagReal    byte = 0x02
	tagText    byte = 0x03
	tagBlob    byte = 0x04
)

// DeriveWatchHMACKey derives a per-watch 32-byte HMAC key from the host watch
// root key using HKDF-SHA-256 (RFC 5869) over the watch ID. The derived key is
// held in memory only and never persisted.
func DeriveWatchHMACKey(hostKey []byte, watchID string) ([]byte, error) {
	if len(hostKey) == 0 {
		return nil, errors.New("host watch key is empty")
	}
	// HKDF-Extract(salt="paintedwolf-watch-v1", IKM=hostKey)
	extractMAC := hmac.New(sha256.New, []byte("paintedwolf-watch-v1"))
	extractMAC.Write(hostKey)
	prk := extractMAC.Sum(nil)

	// HKDF-Expand(PRK, info=watchID, L=32) — single block (counter = 0x01)
	expandMAC := hmac.New(sha256.New, prk)
	expandMAC.Write([]byte(watchID))
	expandMAC.Write([]byte{0x01})
	return expandMAC.Sum(nil), nil
}

// EncodeCanonicalRow encodes values using version-1 length-prefixed
// framing so values containing tag-like bytes can never collide.
func EncodeCanonicalRow(values []sqlshape.ParamValue) []byte {
	var buf bytes.Buffer
	var u32 [4]byte
	binary.BigEndian.PutUint32(u32[:], uint32(len(values)))
	buf.Write(u32[:])

	var u64 [8]byte
	for _, v := range values {
		switch v.Type {
		case sqlshape.ParamNull:
			buf.WriteByte(tagNull)
		case sqlshape.ParamInteger:
			buf.WriteByte(tagInteger)
			binary.BigEndian.PutUint64(u64[:], uint64(v.Int64))
			buf.Write(u64[:])
		case sqlshape.ParamReal:
			buf.WriteByte(tagReal)
			f := v.Float64
			if math.IsNaN(f) {
				f = math.NaN() // canonical quiet NaN
			} else if f == 0 {
				f = 0 // normalize -0 to +0
			}
			binary.BigEndian.PutUint64(u64[:], math.Float64bits(f))
			buf.Write(u64[:])
		case sqlshape.ParamText:
			buf.WriteByte(tagText)
			binary.BigEndian.PutUint64(u64[:], uint64(len(v.Text)))
			buf.Write(u64[:])
			buf.WriteString(v.Text)
		case sqlshape.ParamBlob:
			buf.WriteByte(tagBlob)
			binary.BigEndian.PutUint64(u64[:], uint64(len(v.Blob)))
			buf.Write(u64[:])
			buf.Write(v.Blob)
		default:
			buf.WriteByte(tagNull)
		}
	}
	return buf.Bytes()
}

// RowHash computes HMAC-SHA-256 of the canonical row encoding under watchKey.
func RowHash(watchKey []byte, values []sqlshape.ParamValue) [32]byte {
	mac := hmac.New(sha256.New, watchKey)
	mac.Write([]byte{encodingVersion})
	mac.Write(EncodeCanonicalRow(values))
	var out [32]byte
	copy(out[:], mac.Sum(nil))
	return out
}

// RowMultiset maps row hash -> multiplicity (supports duplicate rows cleanly).
type RowMultiset map[[32]byte]int

// BuildRowMultiset builds the row-hash multiset for a set of rows.
func BuildRowMultiset(watchKey []byte, rows []Row) RowMultiset {
	ms := make(RowMultiset, len(rows))
	for _, r := range rows {
		h := RowHash(watchKey, r.Values)
		ms[h]++
	}
	return ms
}

// ResultDigest computes the order-independent SHA-256 digest of a result
// encoding: version byte, column names, row count, and sorted (hash, count) pairs.
func ResultDigest(columns []string, ms RowMultiset) [32]byte {
	var buf bytes.Buffer
	buf.WriteByte(encodingVersion)

	var u32 [4]byte
	var u64 [8]byte
	binary.BigEndian.PutUint32(u32[:], uint32(len(columns)))
	buf.Write(u32[:])
	for _, col := range columns {
		binary.BigEndian.PutUint64(u64[:], uint64(len(col)))
		buf.Write(u64[:])
		buf.WriteString(col)
	}

	keys := make([][32]byte, 0, len(ms))
	totalRows := 0
	for k, c := range ms {
		if c > 0 {
			keys = append(keys, k)
			totalRows += c
		}
	}
	slices.SortFunc(keys, func(a, b [32]byte) int {
		return bytes.Compare(a[:], b[:])
	})

	binary.BigEndian.PutUint64(u64[:], uint64(totalRows))
	buf.Write(u64[:])
	for _, k := range keys {
		buf.Write(k[:])
		binary.BigEndian.PutUint64(u64[:], uint64(ms[k]))
		buf.Write(u64[:])
	}
	return sha256.Sum256(buf.Bytes())
}

// DiffMultiset computes exact added/removed counts and emptiness transitions
// between two row-hash multisets.
func DiffMultiset(prev, curr RowMultiset) ChangeDescription {
	prevTotal := 0
	currTotal := 0
	added := 0
	removed := 0
	for h, pc := range prev {
		prevTotal += pc
		cc := curr[h]
		if pc > cc {
			removed += pc - cc
		}
	}
	for h, cc := range curr {
		currTotal += cc
		pc := prev[h]
		if cc > pc {
			added += cc - pc
		}
	}
	return ChangeDescription{
		Added:          added,
		Removed:        removed,
		BecameEmpty:    prevTotal > 0 && currTotal == 0,
		BecameNonEmpty: prevTotal == 0 && currTotal > 0,
	}
}

// addedRows returns the rows that prev does not hold, or holds fewer times.
func addedRows(watchKey []byte, prev RowMultiset, rows []Row) []Row {
	seen := make(RowMultiset, len(prev))
	var added []Row
	for _, r := range rows {
		h := RowHash(watchKey, r.Values)
		if seen[h]++; seen[h] > prev[h] {
			added = append(added, r)
		}
	}
	return added
}

// KeyedEntry stores a keyed row's hash and, when KeyDisclosureRetained, its key values.
type KeyedEntry struct {
	RowHash   [32]byte
	KeyValues []sqlshape.ParamValue // populated only for KeyDisclosureRetained
}

// KeyedMap maps key hash -> KeyedEntry.
type KeyedMap map[[32]byte]KeyedEntry

// indexRows checks the actual result before either a baseline or a change
// can consume it. A duplicate cannot be represented by a keyed watch.
func (snap *EvalSnapshot) indexRows(watchKey []byte, analysis *sqlshape.Analysis) *sqlshape.Refusal {
	if len(analysis.KeyColumns) == 0 {
		return nil
	}
	refusal := &sqlshape.Refusal{Reason: sqlshape.RefusalTransitionKey}
	indices := make([]int, len(analysis.KeyColumns))
	for i, key := range analysis.KeyColumns {
		indices[i] = -1
		for column, name := range snap.Columns {
			if strings.EqualFold(name, key) {
				if indices[i] >= 0 {
					return refusal
				}
				indices[i] = column
			}
		}
	}
	index := make(KeyedMap, len(snap.Rows))
	rows := make(map[[32]byte]Row, len(snap.Rows))
	for _, row := range snap.Rows {
		values := make([]sqlshape.ParamValue, len(indices))
		for i, column := range indices {
			if column < 0 || column >= len(row.Values) {
				return refusal
			}
			values[i] = row.Values[column]
		}
		key := RowHash(watchKey, values)
		if _, duplicate := index[key]; duplicate {
			return refusal
		}
		entry := KeyedEntry{RowHash: RowHash(watchKey, row.Values)}
		if analysis.KeyDisclosure == sqlshape.KeyDisclosureRetained {
			entry.KeyValues = values
		}
		index[key], rows[key] = entry, row
	}
	snap.keyed, snap.byKey = index, rows
	return nil
}

// DiffKeyed computes added, removed, updated, became_empty, and became_non_empty
// transitions and returns the rows to deliver (current rows for added/updated;
// retained key values only for removed when KeyDisclosureRetained).
func DiffKeyed(
	prev, curr KeyedMap,
	currRows map[[32]byte]Row,
	disclosure sqlshape.KeyDisclosure,
	stability sqlshape.KeyStability,
	selected []sqlshape.Transition,
) (ChangeDescription, []Row) {
	want := map[sqlshape.Transition]bool{}
	for _, t := range selected {
		want[t] = true
	}
	desc := ChangeDescription{
		KeyStability:   stability,
		BecameEmpty:    len(prev) > 0 && len(curr) == 0,
		BecameNonEmpty: len(prev) == 0 && len(curr) > 0,
	}
	var delivered []Row
	// Deterministic iteration order over key hashes.
	currKeys := sortedHashes(curr)
	for _, kh := range currKeys {
		ce := curr[kh]
		pe, existed := prev[kh]
		if !existed {
			desc.Added++
			if want[sqlshape.TransitionAdded] {
				delivered = append(delivered, currRows[kh])
			}
		} else if pe.RowHash != ce.RowHash {
			desc.Updated++
			if want[sqlshape.TransitionUpdated] {
				delivered = append(delivered, currRows[kh])
			}
		}
	}
	prevKeys := sortedHashes(prev)
	for _, kh := range prevKeys {
		if _, exists := curr[kh]; !exists {
			desc.Removed++
			if disclosure == sqlshape.KeyDisclosureRetained && len(prev[kh].KeyValues) > 0 {
				desc.RemovedKeys = append(desc.RemovedKeys, prev[kh].KeyValues)
			}
		}
	}
	return desc, delivered
}

func sortedHashes[V any](m map[[32]byte]V) [][32]byte {
	keys := make([][32]byte, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b [32]byte) int {
		return bytes.Compare(a[:], b[:])
	})
	return keys
}

// StatementHash computes a stable hex SHA-256 over normalized SQL, mode, typed
// bound parameters, and --attach bindings.
func StatementHash(normalizedSQL string, mode sqlshape.Mode, params []sqlshape.ParamValue, attached map[string]string) string {
	return StatementHashWithDB("", normalizedSQL, mode, params, attached)
}

// StatementHashWithDB computes a stable hex SHA-256 including the target
// database operand so identical queries against distinct roots never collide.
func StatementHashWithDB(database, normalizedSQL string, mode sqlshape.Mode, params []sqlshape.ParamValue, attached map[string]string) string {
	h := sha256.New()
	if database != "" {
		h.Write([]byte(database))
		h.Write([]byte{0})
	}
	h.Write([]byte(mode))
	h.Write([]byte{0})
	h.Write([]byte(normalizedSQL))
	h.Write([]byte{0})
	h.Write(EncodeCanonicalRow(params))
	h.Write([]byte{0})
	aliases := make([]string, 0, len(attached))
	for k := range attached {
		aliases = append(aliases, k)
	}
	slices.Sort(aliases)
	for _, a := range aliases {
		h.Write([]byte(a))
		h.Write([]byte{'='})
		h.Write([]byte(attached[a]))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}
