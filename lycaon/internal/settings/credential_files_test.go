package settings_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/protectedpath"
	"github.com/lycaon/lycaon/internal/sensitivepath"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/odvcencio/gotreesitter/grammars"
)

// fileJudgment is what the host does with one file name in a project.
type fileJudgment struct{ readAsks, writeAsks, indexed bool }

func credentialCatalogBlocks(t *testing.T) map[string][]string {
	t.Helper()
	raw, err := config.ReadEmbedded(config.CredentialFiles)
	testutil.FailErr(t, "read catalog", err)
	var doc map[string]any
	testutil.FailErr(t, "decode catalog", config.DecodeYAML(raw, &doc))
	blocks := map[string][]string{}
	for name, value := range doc {
		entries, _ := value.([]any)
		for _, entry := range entries {
			blocks[name] = append(blocks[name], entry.(string))
		}
	}
	return blocks
}

func credentialFileGate(t *testing.T, posture gate.Posture, layers ...sensitivepath.Layer) func(project, path string, write bool) bool {
	t.Helper()
	locations, err := sensitivepath.Load(append([]sensitivepath.Layer{sensitivepath.Bundled()}, layers...)...)
	testutil.FailErr(t, "load locations", err)
	stageBundledApprovalsYAML(t, "approval_posture: "+string(posture)+"\nrules:\n")
	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
	testutil.FailErr(t, "open approval store", err)
	sources := settingstest.EmptySources()
	sources.Locations = locations
	approvals := settings.NewRuleApprovalGate(store, sources)
	return func(project, path string, write bool) bool {
		result, err := approvals.Evaluate(context.Background(), hitl.ProposedAction{
			Invocation: hitl.ActionInvocation{
				Tool: "file", Files: []string{path},
				NativePathTargets: []hitl.NativePathTarget{{Path: path, Write: write}},
			},
			Scope: hitl.ActionScope{ProjectDir: project, ProjectID: "project", SessionID: "session"},
		})
		testutil.FailErr(t, "evaluate "+path, err)
		return result != nil && result.Decision != nil
	}
}

func saveFile(t *testing.T, path, content string) {
	t.Helper()
	testutil.FailErr(t, "create folder", os.MkdirAll(filepath.Dir(path), 0o700))
	testutil.FailErr(t, "save "+path, os.WriteFile(path, []byte(content), 0o600))
}

// Every reader of the credential-file catalog gives one answer for a name: in
// any letter case, through a link, and with the words a real host or file name
// can carry in the middle.
func TestEveryCredentialFileNameIsJudgedAlike(t *testing.T) {
	credential, writeOnly, free := fileJudgment{true, true, true}, fileJudgment{false, true, true}, fileJudgment{}
	want := map[string]fileJudgment{
		"private_keys": credential, "key_stores": {true, true, false}, "credentials": credential, "tool_settings": writeOnly,
		"examples": free, "source_endings": free, "public_keys": {false, false, true}, "certificate_authorities": {false, true, false},
	}
	blocks := credentialCatalogBlocks(t)
	ordinary := credentialFileGate(t, gate.PostureBalanced)
	project := t.TempDir()
	check := func(block, entry, rel string, want fileJudgment) {
		t.Helper()
		path := filepath.Join(project, "deploy", filepath.FromSlash(rel))
		if got := (fileJudgment{ordinary(project, path, false), ordinary(project, path, true), protectedpath.MayHoldReadableCredentials("deploy/" + rel)}); got != want {
			t.Errorf("%s %q as %s: %+v, want %+v", block, entry, rel, got, want)
		}
	}
	for block, entries := range blocks {
		if block == "public_fields" {
			continue
		}
		judged, ok := want[block]
		if !ok {
			t.Fatalf("catalog block %s has no stated judgment", block)
		}
		for i, entry := range entries {
			glob := entry
			if block == "source_endings" {
				glob = "id_rsa_test" + entry
			}
			fill := func(text string) string {
				return strings.ReplaceAll(strings.ReplaceAll(glob, "**", "*"), "*", text)
			}
			name := fill("prod")
			check(block, entry, name, judged)
			check(block, entry, strings.ToUpper(name), judged)
			if block == "private_keys" || block == "key_stores" {
				for _, middle := range []string{"www.example.com", "api.sample.eu"} {
					check(block, entry, fill(middle), judged)
				}
				check(block, entry, name+".example", free)
				check(block, entry, name+".sample", free)
			}

			target := filepath.Join(project, "links", block, name)
			saveFile(t, target, "content")
			link := filepath.Join(project, "links", block+"-"+string(rune('a'+i%26))+strings.Repeat("x", i/26)+".example")
			testutil.FailErr(t, "link", os.Symlink(target, link))
			if read, write := ordinary(project, link, false), ordinary(project, link, true); read != judged.readAsks || write != judged.writeAsks {
				t.Errorf("%s %q through a link: read asks %t, write asks %t, want %+v", block, entry, read, write, judged)
			}
		}
	}
}

// At Light the project itself is free of questions, at Strict the list still
// decides about reading.
func TestCredentialFileQuestionsFollowThePosture(t *testing.T) {
	for posture, want := range map[gate.Posture]bool{gate.PostureLight: false, gate.PostureStrict: true} {
		t.Run(string(posture), func(t *testing.T) {
			asks := credentialFileGate(t, posture)
			project := t.TempDir()
			for _, group := range []protectedpath.CredentialGroup{protectedpath.PrivateKeys, protectedpath.Credentials} {
				globs, err := protectedpath.CredentialNames(group)
				testutil.FailErr(t, "names of "+string(group), err)
				for _, glob := range globs {
					path := filepath.Join(project, filepath.FromSlash(strings.ReplaceAll(strings.ReplaceAll(glob, "**", "*"), "*", "prod")))
					if read, write := asks(project, path, false), asks(project, path, true); read != want || write != want {
						t.Errorf("%s: read asks %t, write asks %t, want %t", glob, read, write, want)
					}
				}
			}
		})
	}
}

// The name of a public key promises nothing about its content.
func TestPrivateKeyUnderAPublicNameAsks(t *testing.T) {
	asks := credentialFileGate(t, gate.PostureBalanced)
	project := t.TempDir()
	for _, glob := range credentialCatalogBlocks(t)["public_keys"] {
		path := filepath.Join(project, strings.ReplaceAll(glob, "*", "ed25519"))
		saveFile(t, path, "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIexample someone@example.test\n")
		if asks(project, path, false) || asks(project, path, true) {
			t.Errorf("%s asks although it holds a public key", path)
		}
		saveFile(t, path, "-----BEGIN OPENSSH PRIVATE KEY-----\nb3BlbnNz\n-----END OPENSSH PRIVATE KEY-----\n")
		if !asks(project, path, false) || !asks(project, path, true) {
			t.Errorf("%s holds a private key and does not ask", path)
		}
	}
}

// A person's own location that takes a group adds places, and one with names of
// its own is not weakened by the catalog's exemptions.
func TestOwnLocationsKeepTheirNames(t *testing.T) {
	layer := t.TempDir()
	saveFile(t, filepath.Join(layer, "own.yaml"), `version: 1
locations:
  - {id: own-names, title: Our keys, mode: any, protected: true, names: ["*.example"]}
  - {id: own-group, title: Our credentials, mode: any, protected: true, credential_files: private_keys}
`)
	asks := credentialFileGate(t, gate.PostureBalanced, sensitivepath.Dir(layer))
	project := t.TempDir()
	for name, want := range map[string]bool{"server.pem.example": true, "server.pem": true, "server.pem.sample": false, "notes.txt": false} {
		if path := filepath.Join(project, name); asks(project, path, false) != want || asks(project, path, true) != want {
			t.Errorf("%s: asks differ from %t", name, want)
		}
	}
}

// A program file named after a key is source in every language the app reads.
// Data formats stay out, because a key can be saved in one.
func TestSourceEndingsCoverTheLanguagesTheAppReads(t *testing.T) {
	data := []string{"json", "yaml", "xml", "hcl"}
	for _, language := range filekind.SupportedLanguages() {
		for _, ending := range grammars.DetectLanguageByName(language).Extensions {
			ending = strings.ToLower(ending)
			credential := protectedpath.IsCredentialFile("id_rsa_test" + ending)
			if want := slices.Contains(data, language) || ending == ".edn"; credential != want {
				t.Errorf("%s: id_rsa_test%s counts as a key: %t, want %t", language, ending, credential, want)
			}
		}
	}
}
