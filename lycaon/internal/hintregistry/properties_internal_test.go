package hintregistry

import (
	"errors"
	"testing"
)

func TestDecodePropertiesRejectsUnknownFamilyWhenTrusted(t *testing.T) {
	body := []byte(
		"spec_version: '1.0'\nid: TEST_UNKNOWN_FAMILY\nkind: policy\non: tool.rejected\n" +
			"selector: {}\nwhen: 'false'\neffect: block\n" +
			"x-paintedwolf-emit: guard:test\n" +
			"x-paintedwolf-families: [not_a_real_family]\nmessage: m\n",
	)
	if _, err := decodeProperties(body, true); !errors.Is(err, ErrUnknownCodeFamily) {
		t.Fatalf("decodeProperties(trusted, unknown family) error = %v, want %v", err, ErrUnknownCodeFamily)
	}
}
