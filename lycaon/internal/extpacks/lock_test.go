package extpacks

import (
	"reflect"
	"strings"
	"testing"
)

func samplePackage(id, version string) LockedPackage {
	return LockedPackage{
		ID:        id,
		Version:   version,
		Source:    "https://example.com/" + id + ".git",
		Revision:  "rev-" + version,
		Integrity: "sha256:" + version,
		Kind:      PackKindGit,
	}
}

func TestUpsertLockedPackageDoesNotMutateInput(t *testing.T) {
	original := LockFile{Packages: []LockedPackage{
		samplePackage("a", "1.0.0"),
		samplePackage("b", "1.0.0"),
	}}
	before := append([]LockedPackage(nil), original.Packages...)

	_ = upsertLockedPackage(original, samplePackage("a", "2.0.0"))

	for i, pkg := range original.Packages {
		if !reflect.DeepEqual(pkg, before[i]) {
			t.Fatalf("upsertLockedPackage mutated its input: package %d is %+v, want %+v", i, pkg, before[i])
		}
	}
}

func TestUpsertLockedPackageReplacesExisting(t *testing.T) {
	original := LockFile{Packages: []LockedPackage{
		samplePackage("a", "1.0.0"),
		samplePackage("b", "1.0.0"),
	}}

	next := upsertLockedPackage(original, samplePackage("a", "2.0.0"))

	if len(next.Packages) != 2 {
		t.Fatalf("got %d packages, want 2", len(next.Packages))
	}
	pkg, ok := next.Package("a")
	if !ok || pkg.Version != "2.0.0" {
		t.Fatalf("package a is %+v, ok=%v; want version 2.0.0", pkg, ok)
	}
}

func TestUpsertLockedPackageAddsNew(t *testing.T) {
	original := LockFile{Packages: []LockedPackage{samplePackage("a", "1.0.0")}}

	next := upsertLockedPackage(original, samplePackage("c", "1.0.0"))

	if len(next.Packages) != 2 {
		t.Fatalf("got %d packages, want 2", len(next.Packages))
	}
	if _, ok := next.Package("c"); !ok {
		t.Fatalf("package c was not added")
	}
}

func TestDropLockedPackageDoesNotMutateInput(t *testing.T) {
	original := LockFile{Packages: []LockedPackage{
		samplePackage("a", "1.0.0"),
		samplePackage("b", "1.0.0"),
	}}
	before := append([]LockedPackage(nil), original.Packages...)

	_ = dropLockedPackage(original, "a")

	if len(original.Packages) != len(before) {
		t.Fatalf("dropLockedPackage shrank its input: got %d packages, want %d", len(original.Packages), len(before))
	}
	for i, pkg := range original.Packages {
		if !reflect.DeepEqual(pkg, before[i]) {
			t.Fatalf("dropLockedPackage mutated its input: package %d is %+v, want %+v", i, pkg, before[i])
		}
	}
}

func TestDropLockedPackageRemoves(t *testing.T) {
	original := LockFile{Packages: []LockedPackage{
		samplePackage("a", "1.0.0"),
		samplePackage("b", "1.0.0"),
	}}

	next := dropLockedPackage(original, "a")

	if len(next.Packages) != 1 {
		t.Fatalf("got %d packages, want 1", len(next.Packages))
	}
	if _, ok := next.Package("a"); ok {
		t.Fatalf("package a was not removed")
	}
	if _, ok := next.Package("b"); !ok {
		t.Fatalf("package b was unexpectedly removed")
	}
}

func TestEncodeLockDoesNotMutateInput(t *testing.T) {
	original := LockFile{
		LockFormat: LockFormat,
		Packages: []LockedPackage{
			samplePackage("b", "1.0.0"),
			samplePackage("a", "1.0.0"),
		},
	}
	before := append([]LockedPackage(nil), original.Packages...)

	if _, err := EncodeLock(original); err != nil {
		t.Fatalf("EncodeLock: %v", err)
	}

	for i, pkg := range original.Packages {
		if !reflect.DeepEqual(pkg, before[i]) {
			t.Fatalf("EncodeLock mutated its input: package %d is %+v, want %+v (normalizeLock/sort leaked into the caller's slice)", i, pkg, before[i])
		}
	}
}

func TestDiscoverContentForStateDoesNotMutateInput(t *testing.T) {
	t.Run("error path with unsupported lock format preserves unsorted packages", func(t *testing.T) {
		original := LockFile{
			LockFormat: LockFormat + 1,
			Packages: []LockedPackage{
				samplePackage("acme/b", "1.0.0"),
				samplePackage("acme/a", "1.0.0"),
			},
		}
		before := append([]LockedPackage(nil), original.Packages...)
		_, _, _, err := DiscoverContentForState(DeviceState{Desired: EmptyDesired(), Lock: original}, nil)
		if err == nil {
			t.Fatal("expected unsupported lock format error, got nil")
		}
		for i, pkg := range original.Packages {
			if !reflect.DeepEqual(pkg, before[i]) {
				t.Fatalf("DiscoverContentForState mutated input on error: package %d is %+v, want %+v", i, pkg, before[i])
			}
		}
	})

	t.Run("success path preserves caller unsorted packages and whitespace fields", func(t *testing.T) {
		bPkg := samplePackage("acme/b", "1.0.0")
		aPkg := samplePackage("acme/a", "1.0.0")
		bPkg.Ref = "  v1.0.0  "
		original := LockFile{
			LockFormat: LockFormat,
			Packages:   []LockedPackage{bPkg, aPkg},
		}
		before := append([]LockedPackage(nil), original.Packages...)
		desired := EmptyDesired()
		desired.Packs = []DesiredPack{{ID: "acme/b"}, {ID: "acme/a"}}
		content, _, _, err := DiscoverContentForState(DeviceState{Desired: desired, Lock: original}, nil)
		if err != nil {
			t.Fatalf("DiscoverContentForState: %v", err)
		}
		if len(content) == 0 {
			t.Fatal("expected discovered stock content")
		}
		for i, pkg := range original.Packages {
			if !reflect.DeepEqual(pkg, before[i]) {
				t.Fatalf("DiscoverContentForState mutated input on success: package %d is %+v, want %+v", i, pkg, before[i])
			}
		}
	})
}

func TestStockDependencyVersionsDoNotPinTheHost(t *testing.T) {
	for _, version := range []string{"0.9.0", "1.0.0", "2.0.0"} {
		t.Run(version, func(t *testing.T) {
			pkg := samplePackage("acme/kit", "1.0.0")
			pkg.Dependencies = map[string]string{PlatformPackID: version}
			lock := LockFile{LockFormat: LockFormat, Packages: []LockedPackage{pkg}}
			encoded, err := EncodeLock(lock)
			if err != nil {
				t.Fatalf("encode stock selection: %v", err)
			}
			decoded, err := ParseLock("extensions.lock.yaml", encoded)
			if err != nil {
				t.Fatalf("read stock selection: %v", err)
			}
			if !reflect.DeepEqual(decoded, lock) {
				t.Fatalf("lock changed: %+v", decoded)
			}
		})
	}
	pkg := samplePackage("acme/kit", "1.0.0")
	pkg.Dependencies = map[string]string{PlatformPackID: "^1.0.0"}
	if err := ValidateLock(LockFile{LockFormat: LockFormat, Packages: []LockedPackage{pkg}}); err == nil || !strings.Contains(err.Error(), "canonical SemVer") {
		t.Fatalf("nonexact recorded selection: %v", err)
	}
}
