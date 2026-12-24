package protectedpath

import (
	"errors"
	"testing"

	"github.com/lycaon/lycaon/config"
)

func TestCredentialFileCatalogRefusesMalformedCatalogs(t *testing.T) {
	const valid = "version: 1\nprivate_keys: [\"id_rsa*\"]\ncredentials: [\".env\"]\n"
	for name, raw := range map[string]string{
		"version":        "version: 2\nprivate_keys: [\"id_rsa*\"]\ncredentials: [\".env\"]\n",
		"no credentials": "version: 1\nprivate_keys: [\"id_rsa*\"]\n",
		"no keys":        "version: 1\ncredentials: [\".env\"]\n",
		"padded name":    valid + "tool_settings: [\" .npmrc\"]\n",
		"empty name":     valid + "public: [\"\"]\n",
		"empty folder":   valid + "folders: [\"\"]\n",
		"name as path":   valid + "public: [\"docs/*.example\"]\n",
		"capital letter": valid + "tool_settings: [\".NPMRC\"]\n",
		"bad pattern":    valid + "folders: [\"**/[\"]\n",
		"unknown key":    valid + "exempt: [\"x\"]\n",
		"not yaml":       "version: [\n",
	} {
		if _, err := parseCredentialFileCatalog([]byte(raw)); err == nil {
			t.Errorf("%s: catalog accepted", name)
		}
	}
	if _, err := parseCredentialFileCatalog([]byte(valid)); err != nil {
		t.Fatalf("well-formed catalog refused: %v", err)
	}
}

func TestCredentialFileCatalogLoadFailureStops(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("unreadable catalog did not stop the load")
		}
	}()
	mustLoadCredentialFileCatalog(func(config.Rel) ([]byte, error) { return nil, errors.New("missing") })
}
