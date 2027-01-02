package releasecontract

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// ValidateUniqueJSON rejects duplicate object keys (including escaped
// equivalents and nested objects) and trailing tokens after one JSON value.
func ValidateUniqueJSON(raw []byte) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := validateUniqueJSONValue(dec); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return fmt.Errorf("JSON document must contain one value")
	}
	return nil
}

func validateUniqueJSONValue(dec *json.Decoder) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return nil
	}
	switch delim {
	case '{':
		seen := make(map[string]struct{})
		for dec.More() {
			offset := dec.InputOffset()
			keyTok, err := dec.Token()
			if err != nil {
				return err
			}
			key, ok := keyTok.(string)
			if !ok {
				return fmt.Errorf("JSON object key at offset %d must be a string", offset)
			}
			if _, exists := seen[key]; exists {
				return fmt.Errorf("duplicate JSON key %q at byte offset %d", key, offset)
			}
			seen[key] = struct{}{}
			if err := validateUniqueJSONValue(dec); err != nil {
				return err
			}
		}
		_, err := dec.Token()
		return err
	case '[':
		for dec.More() {
			if err := validateUniqueJSONValue(dec); err != nil {
				return err
			}
		}
		_, err := dec.Token()
		return err
	default:
		return fmt.Errorf("unexpected JSON delimiter %q", delim)
	}
}

// DecodeUniqueJSON validates unique keys and single-document EOF before decoding.
func DecodeUniqueJSON(raw []byte, target any) error {
	if err := ValidateUniqueJSON(raw); err != nil {
		return err
	}
	return json.Unmarshal(raw, target)
}

// DecodeStrictUniqueJSON validates unique keys, rejects unknown struct fields,
// and enforces a single JSON document.
func DecodeStrictUniqueJSON(raw []byte, target any) error {
	if err := ValidateUniqueJSON(raw); err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(target); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return fmt.Errorf("retirement catalog must contain one JSON document")
	}
	return nil
}
