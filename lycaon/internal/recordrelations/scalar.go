package recordrelations

import (
	"bytes"
	"errors"
	"unicode/utf8"
)

// Scalar is the stored form of one SQL value. It keeps the storage class, so a
// value reads back as it was bound: an integer is never a real and an empty
// blob is never NULL.
type Scalar struct {
	Kind  string  `json:"k"`
	Text  string  `json:"s,omitempty"`
	Int   int64   `json:"i,omitempty"`
	Float float64 `json:"f,omitempty"`
	Bool  bool    `json:"b,omitempty"`
	Bytes *[]byte `json:"y,omitempty"`
}

// EncodeScalar converts one bound value.
func EncodeScalar(v any) (Scalar, error) {
	switch x := v.(type) {
	case nil:
		return Scalar{Kind: "null"}, nil
	case string:
		if !utf8.ValidString(x) {
			return Scalar{}, errors.New("text value is not valid UTF-8")
		}
		return Scalar{Kind: "text", Text: x}, nil
	case bool:
		return Scalar{Kind: "bool", Bool: x}, nil
	case int64:
		return Scalar{Kind: "int", Int: x}, nil
	case float64:
		return Scalar{Kind: "float", Float: x}, nil
	case []byte:
		if x == nil {
			return Scalar{Kind: "null"}, nil
		}
		cp := append([]byte{}, x...)
		return Scalar{Kind: "blob", Bytes: &cp}, nil
	default:
		return Scalar{}, errors.New("unsupported value type")
	}
}

// Value restores the bound value.
func (v Scalar) Value() (any, error) {
	switch v.Kind {
	case "null":
		return nil, nil
	case "text":
		if !utf8.ValidString(v.Text) {
			return nil, errors.New("stored text is not valid UTF-8")
		}
		return v.Text, nil
	case "bool":
		return v.Bool, nil
	case "int":
		return v.Int, nil
	case "float":
		return v.Float, nil
	case "blob":
		if v.Bytes == nil {
			return nil, errors.New("stored blob has no bytes")
		}
		return append([]byte{}, *v.Bytes...), nil
	default:
		return nil, errors.New("unknown stored value kind")
	}
}

// SameScalar reports whether two values have the same storage class and content.
func SameScalar(a, b any) bool {
	ab, aBlob := a.([]byte)
	bb, bBlob := b.([]byte)
	if aBlob || bBlob {
		return aBlob && bBlob && (ab == nil) == (bb == nil) && bytes.Equal(ab, bb)
	}
	return a == b
}

// CloneScalar copies a value whose bytes the caller may reuse.
func CloneScalar(v any) any {
	if b, ok := v.([]byte); ok {
		if b == nil {
			return nil
		}
		return append([]byte{}, b...)
	}
	return v
}
