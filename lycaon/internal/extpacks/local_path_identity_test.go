package extpacks

import (
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeInertPack(t *testing.T, dir, id, name string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %q: %v", dir, err)
	}
	manifest := "manifest_version: 1\nid: " + id + "\nname: " + name + "\nversion: 1.0.0\ncompatibility:\n  extension_api: \"1\"\n"
	if err := os.WriteFile(filepath.Join(dir, "extension.yaml"), []byte(manifest), 0o600); err != nil {
		t.Fatalf("write manifest %q: %v", dir, err)
	}
}

func TestLocalSourceRejectsEdgeWhitespaceBlankAndBareFileWithoutNeighborRedirect(t *testing.T) {
	tmp := t.TempDir()
	neighbor := filepath.Join(tmp, "work")
	spaced := filepath.Join(tmp, "work ")
	embedded := filepath.Join(tmp, "my packs", "cool pack")
	writeInertPack(t, neighbor, "neighbor-pack", "Trimmed Neighbor")
	writeInertPack(t, spaced, "spaced-pack", "Trailing Space Pack")
	writeInertPack(t, embedded, "embedded-pack", "Embedded Space Pack")

	// Trailing space on path: must be refused rather than silently opening neighbor.
	for _, bad := range []string{
		"path:" + spaced,
		"path:" + spaced + string(filepath.Separator),
		"path: " + neighbor,
		" path:" + neighbor,
		"path:",
		"path:   ",
		"file:" + neighbor,
		"file://" + (&url.URL{Path: filepath.ToSlash(spaced)}).EscapedPath(),
	} {
		if _, err := normalizeInstallSource(bad); err == nil {
			// file:// URLs with %20 pass outer normalizeInstallSource and must fail in fileSourcePath/resolveLinkedLocalSource.
			if !strings.HasPrefix(bad, "file://") {
				t.Fatalf("normalizeInstallSource(%q) unexpectedly succeeded", bad)
			}
		}
		if abs, linked, err := resolveLinkedLocalSource(bad, neighbor); err == nil || linked || abs != "" {
			t.Fatalf("resolveLinkedLocalSource(%q) = (%q, %v, %v), want rejection without redirecting to %q", bad, abs, linked, err, neighbor)
		}
	}

	// Valid exact neighbor and valid embedded spaces are accepted verbatim.
	gotNeighbor, linked, err := resolveLinkedLocalSource("path:"+neighbor, tmp)
	if err != nil || !linked || gotNeighbor != neighbor {
		t.Fatalf("resolveLinkedLocalSource(neighbor) = (%q, %v, %v), want (%q, true, nil)", gotNeighbor, linked, err, neighbor)
	}
	gotEmbedded, linked, err := resolveLinkedLocalSource("path:"+embedded, tmp)
	if err != nil || !linked || gotEmbedded != embedded {
		t.Fatalf("resolveLinkedLocalSource(embedded) = (%q, %v, %v), want (%q, true, nil)", gotEmbedded, linked, err, embedded)
	}
	embeddedURL := "file://" + (&url.URL{Path: filepath.ToSlash(embedded)}).EscapedPath()
	gotEmbeddedURL, linked, err := resolveLinkedLocalSource(embeddedURL, tmp)
	if err != nil || !linked || gotEmbeddedURL != embedded {
		t.Fatalf("resolveLinkedLocalSource(embedded file://) = (%q, %v, %v), want (%q, true, nil)", gotEmbeddedURL, linked, err, embedded)
	}

	// Remote sources with surrounding whitespace continue to normalize.
	remote, err := normalizeInstallSource("  https://example.com/repo.git  ")
	if err != nil || remote != "https://example.com/repo.git" {
		t.Fatalf("normalizeInstallSource(remote) = (%q, %v), want trimmed remote URL", remote, err)
	}
}

func TestLockRejectsEdgeWhitespacePathOnEncodeParseAndDiscover(t *testing.T) {
	tmp := t.TempDir()
	neighbor := filepath.Join(tmp, "work")
	spaced := filepath.Join(tmp, "work ")
	embedded := filepath.Join(tmp, "my packs", "cool pack")
	writeInertPack(t, neighbor, "neighbor-pack", "Trimmed Neighbor")
	writeInertPack(t, spaced, "spaced-pack", "Trailing Space Pack")
	writeInertPack(t, embedded, "embedded-pack", "Embedded Space Pack")

	validWalk, err := walkPackTree(embedded, "embedded-pack", true)
	if err != nil {
		t.Fatalf("walkPackTree(embedded): %v", err)
	}
	validLock := LockFile{
		LockFormat: LockFormat,
		Packages: []LockedPackage{{
			ID:        "embedded-pack",
			Version:   "1.0.0",
			Source:    embedded,
			Integrity: validWalk.Integrity,
			Kind:      PackKindPath,
		}},
	}
	encoded, err := EncodeLock(validLock)
	if err != nil {
		t.Fatalf("EncodeLock(valid embedded): %v", err)
	}
	parsed, err := ParseLock("extensions.lock.yaml", encoded)
	if err != nil {
		t.Fatalf("ParseLock(valid embedded): %v", err)
	}
	if len(parsed.Packages) != 1 || parsed.Packages[0].Source != embedded {
		t.Fatalf("round-tripped source = %+v, want %q", parsed.Packages, embedded)
	}
	ins, err := inspectLockedPackage(parsed.Packages[0])
	if err != nil {
		t.Fatalf("inspectLockedPackage(valid embedded): %v", err)
	}
	if ins.content.Manifest.ID != "embedded-pack" || ins.root != embedded {
		t.Fatalf("inspected = (%q, %q), want (embedded-pack, %q)", ins.content.Manifest.ID, ins.root, embedded)
	}

	// Malformed format-1 lock with trailing space must be rejected on EncodeLock, ParseLock, and inspectLockedPackage.
	badLock := LockFile{
		LockFormat: LockFormat,
		Packages: []LockedPackage{{
			ID:        "spaced-pack",
			Version:   "1.0.0",
			Source:    spaced,
			Integrity: validWalk.Integrity,
			Kind:      PackKindPath,
		}},
	}
	if _, err := EncodeLock(badLock); err == nil {
		t.Fatal("EncodeLock accepted trailing-space PackKindPath source")
	}
	rawMalformedYAML := "lock_format: 1\npackages:\n  - id: neighbor-pack\n    version: 1.0.0\n    source: \"" + spaced + "\"\n    integrity: " + validWalk.Integrity + "\n    kind: path\n"
	if _, err := ParseLock("extensions.lock.yaml", []byte(rawMalformedYAML)); err == nil {
		t.Fatal("ParseLock accepted malformed trailing-space PackKindPath source")
	}
	if _, err := inspectLockedPackage(badLock.Packages[0]); err == nil {
		t.Fatal("inspectLockedPackage accepted trailing-space PackKindPath source instead of refusing")
	}
}
