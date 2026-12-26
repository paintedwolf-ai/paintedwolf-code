//go:build darwin

package confine

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/socketref"
	"github.com/lycaon/lycaon/internal/testutil"
)

// expandForInspection substitutes parameter references with quoted literals for
// structural profile assertions in tests.
func (p sbplProfile) expandForInspection() string {
	if len(p.Params) == 0 {
		return p.Source
	}
	pairs := make([]string, 0, len(p.Params))
	for i := 0; i+1 < len(p.Params); i += 2 {
		pairs = append(pairs, `(param "`+p.Params[i]+`")`, sbplString(p.Params[i+1]))
	}
	return strings.NewReplacer(pairs...).Replace(p.Source)
}

// BuildSeatbeltProfile renders the validated profile with its path parameters
// resolved inline for structural assertions.
func BuildSeatbeltProfile(c Confinement) (string, error) {
	c, err := validateProfileInputs(c)
	if err != nil {
		return "", err
	}
	profile, err := renderSeatbeltProfile(c, socketref.Platform(), &sbplPathRuleWriter{})
	if err != nil {
		return "", err
	}
	return profile.expandForInspection(), nil
}

// Unconfined processes fail positive membership attestation.
func TestAttestationDetectsUnconfined(t *testing.T) {
	// The test process has no applied profile.
	if member, _ := processSandboxed(); member {
		t.Fatal("an unsandboxed process must not report itself as sandboxed")
	}
	if err := attestConfined(); err == nil {
		t.Fatal("attestConfined must fail (detect not-sandboxed) in an unsandboxed process")
	}
}

func TestSBPLProfileCodec(t *testing.T) {
	t.Parallel()

	rawPath := "/tmp/a\xffb/c${x-$(echo 1)}9"
	p := sbplProfile{
		Source: "(version 1)\n(allow file-write* (subpath (param \"P0\")))\n",
		Params: []string{"P0", rawPath},
	}
	encoded, err := p.encode()
	testutil.FailErr(t, "encode", err)
	decoded, err := decodeSBPLProfile([]byte(encoded))
	testutil.FailErr(t, "decode", err)
	if decoded.Source != p.Source || len(decoded.Params) != len(p.Params) || decoded.Params[1] != rawPath {
		t.Fatalf("round-trip mismatch: got %+v, want %+v", decoded, p)
	}
	var markerWriter sbplPathRuleWriter
	if got := sandboxMarkerRule("", &markerWriter); got != "" {
		t.Fatalf("empty marker rule = %q, want empty", got)
	}
	if got := sandboxMarkerRule("/tmp/mark", &markerWriter); got != "(allow file-write-data (literal \"/tmp/mark\"))\n" {
		t.Fatalf("ordinary marker rule = %q", got)
	}
	if got := sandboxMarkerRule("/tmp/a${HOME}b", &markerWriter); got != "(allow file-write-data (literal (param \"P0\")))\n" {
		t.Fatalf("special marker rule = %q", got)
	}

	for _, bad := range []struct {
		name string
		raw  string
	}{
		{"invalid json", "{"},
		{"empty source", `{"source":""}`},
		{"odd params", `{"source":"(version 1)\n","params":["P0"]}`},
	} {
		if _, err := decodeSBPLProfile([]byte(bad.raw)); err == nil {
			t.Errorf("decodeSBPLProfile(%s) succeeded, want error", bad.name)
		}
	}
}

func TestApplySeatbeltRejectsMalformedInputsBeforeSyscall(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		profile sbplProfile
	}{
		{"odd params", sbplProfile{Source: "(version 1)\n", Params: []string{"P0"}}},
		{"nul in source", sbplProfile{Source: "(version 1)\x00"}},
		{"nul in param", sbplProfile{Source: "(version 1)\n", Params: []string{"P0", "/tmp/a\x00b"}}},
	}
	for _, tc := range cases {
		if err := applySeatbelt(tc.profile); err == nil {
			t.Errorf("applySeatbelt(%s) succeeded, want error", tc.name)
		}
	}
}

func TestSBPLPathRuleWriter(t *testing.T) {
	t.Parallel()

	var w sbplPathRuleWriter
	special := `/tmp/a${x-$(echo 1)}9/"quote"\back` + "\n" + `[a](a)$b`
	sub := w.pathRule(sbplSubpath, special)
	if sub != `(subpath (param "P0"))` {
		t.Fatalf("subpath = %q, want (subpath (param \"P0\"))", sub)
	}
	lit := w.pathRule(sbplLiteral, special)
	if lit != `(literal (param "P0"))` {
		t.Fatalf("literal duplicate = %q, want reuse of P0", lit)
	}
	rawNonUTF8 := "/tmp/a\xffb"
	if got := w.pathRule(sbplLiteral, rawNonUTF8); got != `(literal (param "P1"))` {
		t.Fatalf("non-UTF-8 literal = %q, want P1", got)
	}
	if got := w.pathRule(sbplLiteral, "/tmp/ordinary"); got != `(literal "/tmp/ordinary")` {
		t.Fatalf("ordinary literal = %q, want inline literal", got)
	}
	if got := w.pathRule(sbplSubpath, "/Users/jos\u00e9/work"); got != `(subpath "/Users/josé/work")` {
		t.Fatalf("valid UTF-8 subpath = %q, want inline subpath", got)
	}
	if got := w.pathRule(sbplSubpath, "/Users/a${HOME}b/pkg/one"); got != `(subpath (string-append (param "P2") "/pkg/one"))` {
		t.Fatalf("special-prefix subpath 1 = %q, want string-append with P2", got)
	}
	if got := w.pathRule(sbplSubpath, "/Users/a${HOME}b/pkg/two"); got != `(subpath (string-append (param "P2") "/pkg/two"))` {
		t.Fatalf("special-prefix subpath 2 = %q, want reuse of P2", got)
	}
	if len(w.params) != 6 || w.params[0] != "P0" || w.params[1] != special || w.params[2] != "P1" || w.params[3] != rawNonUTF8 || w.params[4] != "P2" || w.params[5] != "/Users/a${HOME}b" {
		t.Fatalf("unexpected params = %q", w.params)
	}

	p := sbplProfile{Source: "(version 1)\n(allow file-write* " + sub + ")\n", Params: w.params}
	expanded := p.expandForInspection()
	if !strings.Contains(expanded, "(subpath "+sbplString(special)+")") {
		t.Fatalf("expanded profile missing quoted literal: %s", expanded)
	}
	if got := (sbplProfile{Source: "(version 1)\n"}).expandForInspection(); got != "(version 1)\n" {
		t.Fatalf("empty-param expand = %q", got)
	}
}

func TestRenderSeatbeltProfileKeepsSpecialPathsOutOfSource(t *testing.T) {
	t.Parallel()

	root := fspath.CanonicalPath(t.TempDir())
	special := filepath.Join(root, "a${x-$(echo 1)}9")
	c := Confinement{
		Roots:     []string{root},
		ReadRoots: []string{special},
		Network:   NetworkDeny,
	}
	p, err := renderSeatbeltProfile(c, socketref.Adapter{CommandEndpoint: false}, &sbplPathRuleWriter{})
	testutil.FailErr(t, "renderSeatbeltProfile", err)
	if strings.Contains(p.Source, "${x-") {
		t.Fatalf("SBPL source must not embed path bytes directly:\n%s", p.Source)
	}
	found := false
	for i := 1; i < len(p.Params); i += 2 {
		if p.Params[i] == special {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("SBPL params missing %q", special)
	}
}

// Every deny rule of a bound confinement carries the action's tag, so no
// refusal the profile makes goes unattributed; an unbound one carries none.
func TestBoundProfileTagsEveryDenyRule(t *testing.T) {
	_, project := projectRules(t)
	c := Confinement{Roots: []string{project}, Network: NetworkDeny, actionBinding: actionBinding{refusalTag: testTag}}
	profile, err := BuildSeatbeltProfile(c)
	testutil.FailErr(t, "build tagged profile", err)
	tag := `(with message "` + refusalTagPrefix + testTag + `")`
	dirTag := `(with message "` + refusalTagPrefix + testTag + " " + refusalDirectoryMarker + `")`
	blocks := strings.Split(profile, "\n(")
	denies, dirDenies := 0, 0
	for _, block := range blocks {
		trimmed := strings.TrimPrefix(block, "(")
		if !strings.HasPrefix(trimmed, "deny ") {
			continue
		}
		denies++
		if strings.HasPrefix(trimmed, "deny file-write-create") && !strings.Contains(trimmed, "(require-not (vnode-type DIRECTORY))") {
			dirDenies++
			if !strings.Contains(block, dirTag) {
				t.Fatalf("directory-create deny rule carries no directory marker:\n(%s", block)
			}
			continue
		}
		if !strings.Contains(block, tag) {
			t.Fatalf("deny rule carries no action tag:\n(%s", block)
		}
	}
	if denies < 2 || dirDenies < 2 {
		t.Fatalf("profile rendered %d deny rules (%d directory-create):\n%s", denies, dirDenies, profile)
	}

	c.refusalTag = ""
	untagged, err := BuildSeatbeltProfile(c)
	testutil.FailErr(t, "build untagged profile", err)
	if strings.Contains(untagged, "with message") {
		t.Fatalf("unbound profile carries a tag:\n%s", untagged)
	}
}

// A Seatbelt profile refuses a socket grant whose realization differs from
// the one its adapter declares: a host-served endpoint over a retained object,
// or the kernel pathname otherwise.
func TestSeatbeltSocketGrantFollowsTheAdapter(t *testing.T) {
	for _, endpoint := range []bool{false, true} {
		want := socketref.KernelPathname
		if endpoint {
			want = socketref.RetainedObject
		}
		for _, mode := range []socketref.Enforcement{socketref.KernelPathname, socketref.RetainedObject} {
			binding := socketref.Binding{Enforcement: mode}
			if mode == socketref.RetainedObject {
				binding.ID = "reference"
			}
			c := Confinement{SocketGrants: []SocketGrant{{ApprovedPath: "/run/service.sock", ResolvedPath: "/run/service.sock", Binding: binding}}}
			_, err := renderSeatbeltProfile(c, socketref.Adapter{CommandEndpoint: endpoint}, &sbplPathRuleWriter{})
			var refused *SocketResolveError
			mismatch := errors.As(err, &refused) && refused.Code == SocketResolveRefused
			if mismatch != (mode != want) || (mode == want && !endpoint && err != nil) {
				t.Fatalf("endpoint %v mode %s: %v", endpoint, mode, err)
			}
		}
	}
}

func TestHostServiceNetworkRuleAdmitsExactLiteral(t *testing.T) {
	dir, err := socketref.ServiceDirectory()
	testutil.FailErr(t, "service directory", err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "service")
	listenUnix(t, path)

	service, release, err := ServeHostSocket(path)
	testutil.FailErr(t, "serve host socket", err)
	defer release()
	prepared, err := prepareRequest(Request{HostServices: []HostService{service}})
	testutil.FailErr(t, "prepare request", err)
	canonical := fspath.CanonicalPath(path)

	var profile strings.Builder
	var paths sbplPathRuleWriter
	testutil.FailErr(t, "network rules", writeNetworkRules(&profile, &paths, Confinement{Network: NetworkDeny, HostServicePaths: prepared.HostServicePaths}))
	expanded := sbplProfile{Source: profile.String(), Params: paths.params}.expandForInspection()
	if !strings.Contains(expanded, "(allow network-outbound (literal "+sbplString(canonical)+"))") {
		t.Fatalf("profile does not admit the service:\n%s", expanded)
	}
}

func TestProtectedFileGrantSeatbeltProfileCoversOnlyTheApprovedFile(t *testing.T) {
	dir, _ := credentialStoreFixture(t)
	resolved, err := filepath.EvalSymlinks(dir)
	testutil.FailErr(t, "EvalSymlinks", err)
	target := filepath.Join(resolved, "config.json")
	var b strings.Builder
	var paths sbplPathRuleWriter
	FilesystemRules{rules: []fsRule{protectedGrantRule([]ProtectedPathGrant{{ResolvedPath: target}})}}.render(&b, &paths, "", "")
	profile := sbplProfile{Source: b.String(), Params: paths.params}.expandForInspection()
	if !strings.Contains(profile, "(literal \""+target+"\")") {
		t.Fatalf("profile does not cover approved file %q: %s", target, profile)
	}
	for _, path := range []string{
		filepath.Join(resolved, ".tmp-config.json2451927"),
		filepath.Join(resolved, "config.json.lock"),
		filepath.Join(resolved, "config.json.bak"),
		filepath.Join(resolved, "config.json1234567"),
		filepath.Join(resolved, "cli-plugins", "docker-buildx"),
		filepath.Join(resolved, "cli-plugins", "config.json"),
		filepath.Join(resolved, "contexts", "meta", "config.json"),
		filepath.Join(resolved, "trust", "config.json"),
		filepath.Join(resolved, "daemon.json"),
		filepath.Join(filepath.Dir(resolved), ".ssh", "config.json"),
	} {
		if strings.Contains(profile, path) {
			t.Errorf("exact file grant unexpectedly mentions sibling %q: %s", path, profile)
		}
	}
}

// The profile has to carry the transaction, and it has to carry it after the
// denies: literal for files, subpath for approved directories.
func TestProfileEmitsProtectedGrantsAfterTheDenies(t *testing.T) {
	dir, target := credentialStoreFixture(t)
	fileGrant := NewProtectedPathGrant(target)
	dirGrant := NewProtectedPathGrant(dir + string(filepath.Separator))

	var b strings.Builder
	var paths sbplPathRuleWriter
	FilesystemRules{rules: []fsRule{protectedGrantRule([]ProtectedPathGrant{fileGrant, dirGrant})}}.render(&b, &paths, "", "")

	profile := sbplProfile{Source: b.String(), Params: paths.params}.expandForInspection()
	if !strings.Contains(profile, "(allow file-write*") {
		t.Fatalf("profile fragment = %q, want an allow block", profile)
	}
	if !strings.Contains(profile, "(literal \""+fileGrant.ResolvedPath+"\")") {
		t.Fatalf("profile fragment = %q, want a literal for the file grant", profile)
	}
	if !strings.Contains(profile, "(subpath \""+dirGrant.ResolvedPath+"\")") {
		t.Fatalf("profile fragment = %q, want a subpath for the directory grant", profile)
	}
}

// The read floor denies key material at the kernel; an approved read grant
// punches exactly the declared file back through.
func TestProfileReadDeniesKeyMaterialWithGrantPunchSeatbelt(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("LYCAON_CONFIG_DIR", filepath.Join(home, ".config", "paintedwolf"))
	sshDir := filepath.Join(home, ".ssh")
	testutil.FailErr(t, "mkdir", os.MkdirAll(sshDir, 0o700))
	key := filepath.Join(sshDir, "id_ed25519")

	p, err := BuildSeatbeltProfile(Confinement{
		Roots:               []string{t.TempDir()},
		ProtectedReadGrants: []ProtectedPathGrant{NewProtectedPathGrant(key)},
	})
	testutil.FailErr(t, "BuildSeatbeltProfile", err)
	resolvedSSH := fspath.CanonicalPath(sshDir)
	if !strings.Contains(p, "(deny file-read*") || !strings.Contains(p, "(subpath \""+resolvedSSH+"\")") {
		t.Fatalf("profile must read-deny the key-material tree:\n%s", p)
	}
	if !strings.Contains(p, "(literal \""+fspath.CanonicalPath(key)+"\")") {
		t.Fatalf("approved read grant must punch the exact file:\n%s", p)
	}
}
