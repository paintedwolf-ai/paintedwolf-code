//go:build darwin

package confine

import (
	"encoding/json"
	"fmt"
)

func (p sbplProfile) encode() (string, error) {
	raw, err := json.Marshal(p)
	if err != nil {
		return "", fmt.Errorf("encode seatbelt profile: %w", err)
	}
	return string(raw), nil
}

func decodeSBPLProfile(raw []byte) (sbplProfile, error) {
	var p sbplProfile
	if err := json.Unmarshal(raw, &p); err != nil {
		return sbplProfile{}, fmt.Errorf("decode seatbelt profile: %w", err)
	}
	if p.Source == "" {
		return sbplProfile{}, fmt.Errorf("empty seatbelt profile source")
	}
	if len(p.Params)%2 != 0 {
		return sbplProfile{}, fmt.Errorf("odd seatbelt parameter count %d", len(p.Params))
	}
	return p, nil
}
