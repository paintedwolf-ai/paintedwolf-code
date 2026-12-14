package protectedpath

import (
	"errors"
	"testing"

	"github.com/lycaon/lycaon/config"
)

func TestCredentialFileCatalogRefusesMalformedCatalogs(t *testing.T) {
	for name, raw := range map[string]string{
		"version":     "version: 2\nfiles: [\"**/.env\"]\n",
		"no files":    "version: 1\ntemplates: [\"**/*.example\"]\n",
		"padded glob": "version: 1\nfiles: [\" **/.env\"]\n",
		"empty glob":  "version: 1\nfiles: [\"**/.env\"]\ntemplates: [\"\"]\n",
		"unknown key": "version: 1\nfiles: [\"**/.env\"]\nexempt: [\"x\"]\n",
		"not yaml":    "version: [\n",
	} {
		if _, _, err := parseCredentialFileCatalog([]byte(raw)); err == nil {
			t.Fatalf("%s: catalog accepted", name)
		}
	}
	files, templates, err := parseCredentialFileCatalog([]byte("version: 1\nfiles: [\"**/.env\"]\ntemplates: [\"**/*.example\"]\n"))
	if err != nil || len(files) != 1 || len(templates) != 1 {
		t.Fatalf("well-formed catalog = %v %v %v", files, templates, err)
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
