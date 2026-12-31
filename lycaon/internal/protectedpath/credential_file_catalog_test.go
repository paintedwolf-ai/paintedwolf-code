package protectedpath

import (
	"errors"
	"testing"

	"github.com/lycaon/lycaon/config"
)

func TestCredentialFileCatalogRefusesMalformedCatalogs(t *testing.T) {
	for name, raw := range map[string]string{
		"version":       "version: 2\nfiles: [\"**/.env\"]\n",
		"no files":      "version: 1\ntemplates: [\"**/*.example\"]\n",
		"padded glob":   "version: 1\nfiles: [\" **/.env\"]\n",
		"empty glob":    "version: 1\nfiles: [\"**/.env\"]\ntemplates: [\"\"]\n",
		"padded folder": "version: 1\nfiles: [\"**/.env\"]\nfolders: [\"**/.ssh \"]\n",
		"unknown key":   "version: 1\nfiles: [\"**/.env\"]\nexempt: [\"x\"]\n",
		"not yaml":      "version: [\n",
	} {
		if _, err := parseCredentialFileCatalog([]byte(raw)); err == nil {
			t.Fatalf("%s: catalog accepted", name)
		}
	}
	catalog, err := parseCredentialFileCatalog([]byte("version: 1\nfiles: [\"**/.env\"]\ntemplates: [\"**/*.example\"]\n"))
	if err != nil || len(catalog.Files) != 1 || len(catalog.Templates) != 1 {
		t.Fatalf("well-formed catalog = %+v %v", catalog, err)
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
