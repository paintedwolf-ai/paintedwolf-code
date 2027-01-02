package search

import (
	"cmp"
	"encoding/binary"
	"errors"

	"github.com/lycaon/lycaon/internal/tools/native/textutil"
)

// fzfRecord is one matched line. index is its place in the input.
type fzfRecord struct {
	sortKey uint64
	index   int64
	output  []byte
}

const (
	fzfRecordOverheadBytes = 40
	fzfRecordHeaderBytes   = 16
)

var errCorruptFzfRecord = errors.New("corrupt fzf spill record")

// fzfSortValues ranks by score and then by input order, which --tac reverses.
func fzfSortValues(tac bool) textutil.SortValues[fzfRecord] {
	return textutil.SortValues[fzfRecord]{
		Compare: func(a, b fzfRecord) (int, error) {
			if order := cmp.Compare(a.sortKey, b.sortKey); order != 0 {
				return order, nil
			}
			if tac {
				a, b = b, a
			}
			return cmp.Compare(a.index, b.index), nil
		},
		Size: func(record fzfRecord) int64 { return int64(len(record.output)) + fzfRecordOverheadBytes },
		Encode: func(dst []byte, record fzfRecord) ([]byte, error) {
			dst = binary.BigEndian.AppendUint64(dst, record.sortKey)
			dst = binary.BigEndian.AppendUint64(dst, uint64(record.index))
			return append(dst, record.output...), nil
		},
		Decode: func(raw []byte) (fzfRecord, error) {
			if len(raw) < fzfRecordHeaderBytes {
				return fzfRecord{}, errCorruptFzfRecord
			}
			return fzfRecord{
				sortKey: binary.BigEndian.Uint64(raw), index: int64(binary.BigEndian.Uint64(raw[8:])), output: raw[fzfRecordHeaderBytes:],
			}, nil
		},
	}
}
