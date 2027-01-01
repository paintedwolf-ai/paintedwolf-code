package detectionpack

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Every declared OS credential store is key material, and every readable store
// is a declared OS credential store.
func TestBundledOSCredentialStoresAreDeclaredKeyMaterial(t *testing.T) {
	keys, err := BundledKeyMaterialPaths()
	testutil.FailErr(t, "BundledKeyMaterialPaths failed", err)
	stores, err := BundledOSCredentialStores()
	testutil.FailErr(t, "BundledOSCredentialStores failed", err)
	if len(stores.Paths) == 0 || len(stores.Readable) == 0 {
		t.Fatalf("key-material pack declares no OS credential stores: %+v", stores)
	}
	for _, path := range stores.Paths {
		if !slices.Contains(keys, path) {
			t.Errorf("OS credential store %s is not a key-material path", path)
		}
	}
	for _, path := range stores.Readable {
		if !slices.Contains(stores.Paths, path) {
			t.Errorf("readable store %s is not a declared OS credential store", path)
		}
	}
}

func TestReadableStoreMustBeAnOSCredentialStore(t *testing.T) {
	rules := []Rule{{ID: "readable-only", Supported: true, Tags: []string{TagOSCredentialStoreReadable}}}
	if _, err := osCredentialStoresFromRules(rules); err == nil {
		t.Fatal("a readable store outside the OS credential stores was accepted")
	}
}

func TestFloorPathsAndLegacyTargetFileOverlay(t *testing.T) {
	credPaths, err := BundledCredentialStorePaths()
	testutil.FailErr(t, "BundledCredentialStorePaths", err)
	keyPaths, err := BundledKeyMaterialPaths()
	testutil.FailErr(t, "BundledKeyMaterialPaths", err)
	for _, want := range []string{"~/.aws/", "~/.docker/config.json", "~/.npmrc"} {
		if !slices.Contains(credPaths, want) {
			t.Fatalf("BundledCredentialStorePaths missing %q: %v", want, credPaths)
		}
	}
	for _, want := range []string{"~/.ssh/", "~/.gnupg/", "~/.password-store/"} {
		if !slices.Contains(keyPaths, want) {
			t.Fatalf("BundledKeyMaterialPaths missing %q: %v", want, keyPaths)
		}
	}

	// A user rule extending credential-stores with legacy TargetFile still extends the floor.
	overlayDir := t.TempDir()
	packDir := filepath.Join(overlayDir, CredentialStorePackID)
	ruleDir := filepath.Join(packDir, "rules")
	testutil.FailErr(t, "mkdir overlay rules", os.MkdirAll(ruleDir, 0o755))
	testutil.FailErr(t, "write overlay pack.yaml", os.WriteFile(filepath.Join(packDir, "pack.yaml"), []byte("id: credential-stores\nlabel: Credential Stores Overlay\ndescription: Custom credential store paths.\n"), 0o644))
	legacyRule := `title: Custom CLI store
id: 11111111-2222-4333-8444-555555555555
description: Custom CLI credential store overlay using legacy TargetFile.
references:
  - https://example.test/custom-cli
author: Test Author
date: '2026-08-10'
modified: '2026-08-11'
status: stable
logsource: {product: lycaon, service: tool_exec}
detection:
  selection:
    TargetFile|contains:
      - '~/.custom-cli/token'
  condition: selection
level: low
tags: [lycaon.effect.local]
`
	testutil.FailErr(t, "write legacy overlay rule", os.WriteFile(filepath.Join(ruleDir, "custom.yml"), []byte(legacyRule), 0o644))
	overlayPack, warnings := ParsePack(devicePackFiles(packDir))
	if overlayPack == nil || len(warnings) > 0 {
		t.Fatalf("ParsePack legacy overlay: pack=%v warnings=%v", overlayPack, warnings)
	}
	cat, err := LoadCatalog(shippedInput(t))
	testutil.FailErr(t, "LoadCatalog", err)
	for i := range cat.Packs {
		if cat.Packs[i].ID == CredentialStorePackID {
			cat.Packs[i].Rules = append(cat.Packs[i].Rules, overlayPack.Rules...)
		}
	}
	matcher := NewMatcher(cat)
	if !slices.Contains(matcher.CredentialStorePaths(), "~/.custom-cli/token") {
		t.Fatalf("CredentialStorePaths did not include legacy TargetFile overlay: %v", matcher.CredentialStorePaths())
	}
}

func TestFloorWriteRulesIgnoreReadsMatchWrites(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cat, err := LoadCatalog(shippedInput(t))
	testutil.FailErr(t, "LoadCatalog", err)
	source := NewGateSource(NewMatcher(cat))
	awsConfig := filepath.Join(home, ".aws", "config")
	awsCreds := filepath.Join(home, ".aws", "credentials")
	awsTemp := filepath.Join(home, ".aws", ".tmp-credentials88123")
	sshKey := filepath.Join(home, ".ssh", "id_ed25519")

	isFloorMatch := func(m hitl.DetectionMatch) bool {
		return m.PackID == CredentialStorePackID || m.PackID == KeyMaterialPackID
	}

	notes := filepath.Join(t.TempDir(), "notes.txt")

	// Reading protected files and carrying an unused ApprovedFileAccess must not match floor write rules.
	for _, nonWriteAction := range []struct {
		name   string
		action hitl.ProposedAction
	}{
		{
			name: "builtin read aws config",
			action: hitl.ProposedAction{Invocation: hitl.ActionInvocation{
				Tool: "read", Files: []string{awsConfig},
				NativePathTargets: []hitl.NativePathTarget{{Path: awsConfig, Write: false}},
			}},
		},
		{
			name: "installed program reading aws config",
			action: hitl.ProposedAction{Invocation: hitl.ActionInvocation{
				Tool: "command", Args: map[string]any{"command": "cat " + awsConfig},
				Files:             []string{awsConfig},
				NativePathTargets: []hitl.NativePathTarget{{Path: awsConfig, Write: false}},
			}},
		},
		{
			name: "installed program reading ssh key",
			action: hitl.ProposedAction{Invocation: hitl.ActionInvocation{
				Tool: "command", Args: map[string]any{"command": "cat " + sshKey},
				Files:             []string{sshKey},
				NativePathTargets: []hitl.NativePathTarget{{Path: sshKey, Write: false}},
			}},
		},
		{
			name: "approved write path alone without a file write",
			action: hitl.ProposedAction{Invocation: hitl.ActionInvocation{
				Tool:               "command",
				Args:               map[string]any{"command": "aws configure set aws_access_key_id AKIA"},
				ApprovedFileAccess: []pathgrant.Path{{Path: awsTemp, Access: pathgrant.AccessWrite}},
			}},
		},
		{
			name: "approved write path plus unrelated file change",
			action: hitl.ProposedAction{Invocation: hitl.ActionInvocation{
				Tool:               "write",
				Files:              []string{notes},
				NativePathTargets:  []hitl.NativePathTarget{{Path: notes, Write: true, Change: hitl.FileContent}},
				ApprovedFileAccess: []pathgrant.Path{{Path: awsCreds, Access: pathgrant.AccessWrite}},
			}},
		},
	} {
		if m, ok := source.MatchAction(nonWriteAction.action, gate.PostureStrict); ok && isFloorMatch(m) {
			t.Errorf("%s matched floor write rule %s/%s", nonWriteAction.name, m.PackID, m.RuleID)
		}
	}

	// Writing, replacing, and deleting match through both built-in tools and installed programs,
	// and a real write to an approved path matches and names that exact file.
	for _, writeCase := range []struct {
		name      string
		action    hitl.ProposedAction
		wantPack  string
		wantFiles []int
	}{
		{
			name: "builtin write aws credentials",
			action: hitl.ProposedAction{Invocation: hitl.ActionInvocation{
				Tool: "write", Files: []string{awsCreds},
				NativePathTargets: []hitl.NativePathTarget{{Path: awsCreds, Write: true, Change: hitl.FileContent}},
			}},
			wantPack:  CredentialStorePackID,
			wantFiles: []int{0},
		},
		{
			name: "builtin delete ssh key",
			action: hitl.ProposedAction{Invocation: hitl.ActionInvocation{
				Tool: "delete", Files: []string{sshKey},
				NativePathTargets: []hitl.NativePathTarget{{Path: sshKey, Write: true, Change: hitl.FileRemoval}},
			}},
			wantPack:  KeyMaterialPackID,
			wantFiles: []int{0},
		},
		{
			name: "installed program replacing ssh key",
			action: hitl.ProposedAction{Invocation: hitl.ActionInvocation{
				Tool: "command", Args: map[string]any{"command": "mv tmp " + sshKey},
				Files:             []string{sshKey},
				NativePathTargets: []hitl.NativePathTarget{{Path: sshKey, Write: true, Change: hitl.FileMove}},
			}},
			wantPack:  KeyMaterialPackID,
			wantFiles: []int{0},
		},
		{
			name: "real write to approved path names that exact file",
			action: hitl.ProposedAction{Invocation: hitl.ActionInvocation{
				Tool:  "write",
				Files: []string{notes, awsTemp},
				NativePathTargets: []hitl.NativePathTarget{
					{Path: notes, Write: true, Change: hitl.FileContent},
					{Path: awsTemp, Write: true, Change: hitl.FileContent},
				},
				ApprovedFileAccess: []pathgrant.Path{{Path: awsTemp, Access: pathgrant.AccessWrite}},
			}},
			wantPack:  CredentialStorePackID,
			wantFiles: []int{1},
		},
	} {
		matches := source.ActionMatches(writeCase.action, gate.PostureStrict)
		var matched *hitl.ActionDetection
		for i := range matches {
			if matches[i].PackID == writeCase.wantPack {
				matched = &matches[i]
				break
			}
		}
		if matched == nil {
			t.Errorf("%s: ActionMatches = %+v, want pack %q", writeCase.name, matches, writeCase.wantPack)
			continue
		}
		if !slices.Equal(matched.Files, writeCase.wantFiles) {
			t.Errorf("%s: matched files = %v, want %v", writeCase.name, matched.Files, writeCase.wantFiles)
		}
	}
}
