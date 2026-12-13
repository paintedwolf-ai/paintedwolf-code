package editordoc

import (
	"bytes"
	"context"
	"crypto/cipher"
	"database/sql/driver"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	"github.com/lycaon/lycaon/internal/credentialstore"
)

const editorRecoveryNamespace = "editor-recovery"
const sealedEditor = "pw-editor-v1:"
const sealedUndo = `[{"meta":{},"sealed":"pw-editor-v1:`

var ErrRecoveryUnavailable = errors.New("editor recovery data requires the original device vault")

// recoveryCell binds encrypted content to the record and column that own it.
// The SQL id and revision are scanned before the content in a multi-column read.
type recoveryCell struct {
	ctx      context.Context
	store    *Store
	id       *string
	revision *int64
	column   string
	text     *string
	blob     *[]byte
	// quarantined binds unverified mixed-format material outside the normal reader.
	quarantined bool
}

func (s *Store) text(ctx context.Context, id *string, column string, val *string) recoveryCell {
	return recoveryCell{ctx: ctx, store: s, id: id, column: column, text: val}
}

func (s *Store) bytes(ctx context.Context, id *string, revision *int64, column string, val *[]byte) recoveryCell {
	return recoveryCell{ctx: ctx, store: s, id: id, revision: revision, column: column, blob: val}
}

func (cell recoveryCell) binding() []byte {
	rev := ""
	if cell.revision != nil {
		rev = strconv.FormatInt(*cell.revision, 10)
	}
	// Length framing also supports caller-assigned identifiers containing delimiters.
	binding := fmt.Sprintf("%d:%s:%s:%s", len(*cell.id), *cell.id, cell.column, rev)
	if cell.quarantined {
		binding += ":unconfirmed-prior-envelope"
	}
	return []byte(binding)
}

func (s *Store) recoveryCipher(ctx context.Context) (cipher.AEAD, error) {
	s.keyMu.Lock()
	defer s.keyMu.Unlock()
	if s.key == nil {
		block, err := credentialstore.RecoveryCipher(ctx, s.dataDir, editorRecoveryNamespace)
		if err != nil {
			return nil, err
		}
		s.key = block
	}
	return s.key, nil
}

func (cell recoveryCell) Value() (driver.Value, error) {
	var plain []byte
	if cell.text != nil {
		plain = []byte(*cell.text)
	} else {
		plain = *cell.blob
	}
	if len(plain) == 0 || cell.store.memory {
		if cell.text != nil {
			return *cell.text, nil
		}
		return plain, nil
	}
	block, err := cell.store.recoveryCipher(cell.ctx)
	if err != nil {
		return nil, err
	}
	sealed := block.Seal(nil, nil, plain, cell.binding())
	if cell.column == "undo_bytes" {
		// Older schemas require an array with an object-valued meta field.
		return []byte(sealedUndo + base64.RawStdEncoding.EncodeToString(sealed) + `"}]`), nil
	}
	if cell.text != nil {
		encoded := sealedEditor + base64.RawStdEncoding.EncodeToString(sealed)
		if cell.column == "mutation_response_json" {
			return strconv.Quote(encoded), nil
		}
		return encoded, nil
	}
	return append([]byte(sealedEditor), sealed...), nil
}

func (cell recoveryCell) Scan(src any) error {
	var value []byte
	switch data := src.(type) {
	case nil:
	case []byte:
		value = data
	case string:
		value = []byte(data)
	default:
		return fmt.Errorf("unexpected editor recovery column type %T", src)
	}
	if len(value) > 0 && !cell.store.memory {
		var err error
		value, err = cell.open(value)
		if err != nil {
			return err
		}
	}
	if cell.text != nil {
		*cell.text = string(value)
	} else {
		*cell.blob = bytes.Clone(value)
	}
	return nil
}

func (cell recoveryCell) decodeEnvelope(value []byte) ([]byte, error) {
	textEncoding := cell.text != nil
	if cell.column == "undo_bytes" && bytes.HasPrefix(value, []byte(sealedUndo)) {
		var records []struct {
			Sealed string `json:"sealed"`
		}
		if err := json.Unmarshal(value, &records); err != nil || len(records) != 1 {
			return nil, ErrRecoveryUnavailable
		}
		value = []byte(records[0].Sealed)
		textEncoding = true
	} else if cell.column == "mutation_response_json" && bytes.HasPrefix(value, []byte(`"`+sealedEditor)) {
		var encoded string
		if json.Unmarshal(value, &encoded) != nil {
			return nil, ErrRecoveryUnavailable
		}
		value = []byte(encoded)
	}
	sealed, ok := bytes.CutPrefix(value, []byte(sealedEditor))
	if !ok {
		return nil, ErrRecoveryUnavailable
	}
	if textEncoding {
		raw, err := base64.RawStdEncoding.DecodeString(string(sealed))
		if err != nil {
			return nil, ErrRecoveryUnavailable
		}
		sealed = raw
	}
	if len(sealed) < editorCipherOverhead {
		return nil, ErrRecoveryUnavailable
	}
	return sealed, nil
}

func (cell recoveryCell) open(value []byte) ([]byte, error) {
	sealed, err := cell.decodeEnvelope(value)
	if err != nil {
		return nil, err
	}
	block, err := cell.store.recoveryCipher(cell.ctx)
	if err != nil {
		return nil, err
	}
	plain, err := block.Open(nil, nil, sealed, cell.binding())
	if err != nil {
		return nil, ErrRecoveryUnavailable
	}
	return plain, nil
}

// GCMWithRandomNonce prepends a 12-byte nonce and appends a 16-byte tag.
const editorCipherOverhead = 28

func editorPlainBytes(stored int64) int64 {
	if stored == 0 {
		return 0
	}
	return (stored-int64(len(sealedEditor)))*3/4 - editorCipherOverhead
}

func (s *Store) storedEditorBytes(plain int64) int64 {
	if plain == 0 || s.memory {
		return plain
	}
	return int64(len(sealedEditor)) + ((plain+editorCipherOverhead)*4+2)/3
}
