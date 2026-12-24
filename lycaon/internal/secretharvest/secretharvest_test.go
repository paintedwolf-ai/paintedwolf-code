package secretharvest_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/secretharvest"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testutil"
)

func fingerprinter(t *testing.T) *secretmatch.Fingerprinter {
	t.Helper()
	fp, err := secretmatch.NewFingerprinter(bytes.Repeat([]byte{0x2a}, 32))
	testutil.FailErr(t, "NewFingerprinter", err)
	return fp
}

func harvestFile(rt *secretharvest.Runtime, root, container, content string) []secretharvest.Value {
	return rt.Harvest(secretharvest.ContainerRead{RootSessionID: root, Container: container, Content: []byte(content)})
}

// Container parsing retains names and drops values below the match floor.
func TestHarvestParsesDotenvWithFloor(t *testing.T) {
	rt := secretharvest.NewRuntime(fingerprinter(t))
	values := harvestFile(rt, "sess", ".env",
		"# comment\nexport STRIPE_KEY=\"zebra-purple-42\"\nPORT=3000\nDEBUG=true\nDATABASE_URL=postgres://u:p@h/db\n")
	byName := map[string]secretharvest.Value{}
	for _, v := range values {
		byName[v.Name] = v
	}
	if _, ok := byName["STRIPE_KEY"]; !ok {
		t.Fatalf("unshapen value must harvest: %+v", values)
	}
	if _, ok := byName["DATABASE_URL"]; !ok {
		t.Fatalf("URL credential must harvest: %+v", values)
	}
	if _, ok := byName["PORT"]; ok {
		t.Fatal("a port is under the floor")
	}
	if _, ok := byName["DEBUG"]; ok {
		t.Fatal("a boolean is under the floor")
	}
	if byName["STRIPE_KEY"].Secret() != "zebra-purple-42" {
		t.Fatal("quotes must strip")
	}
	if byName["STRIPE_KEY"].Fingerprint == "" {
		t.Fatal("harvested values carry fingerprints")
	}
}

func TestHasMatchesHarvestedFingerprint(t *testing.T) {
	fp := fingerprinter(t)
	rt := secretharvest.NewRuntime(fp)
	values := harvestFile(rt, "sess", ".env", "SESSION_SECRET=zebra-purple-42\n")
	if len(values) != 1 {
		t.Fatalf("harvested %d values", len(values))
	}
	if !rt.Has("sess", values[0].Fingerprint) {
		t.Fatal("Has must see the harvested fingerprint")
	}
	if rt.Has("other", values[0].Fingerprint) {
		t.Fatal("Has must not leak across session trees")
	}
	if rt.Has("sess", fp.Fingerprint("not-harvested-value")) {
		t.Fatal("Has must miss an unknown fingerprint")
	}
}

// Declared values use the managed exact-match floor.
func TestRememberUsesLowerFloorForManagedValues(t *testing.T) {
	rt := secretharvest.NewRuntime(fingerprinter(t))
	const short = "Ky7-Lp"
	managed := rt.Remember("root-1", secretmatch.Remembered{
		Secret: short, Name: "deploy key", Origin: "managed secret",
		RuleID: secretmatch.ManagedRuleID, Title: secretmatch.ManagedRuleTitle,
		Source: secretmatch.SourceRememberedMatch, NonDisclosable: true,
	})
	if len(managed) != 1 || managed[0].Secret() != short {
		t.Fatalf("declared managed value was dropped below the harvested floor: %+v", managed)
	}
	guess := rt.Remember("root-1", secretmatch.Remembered{
		Secret: short + "!", Name: "MODE", Origin: ".env",
		Source: secretmatch.SourceRememberedMatch,
	})
	if len(guess) != 0 {
		t.Fatalf("undeclared value below the harvested floor was admitted: %+v", guess)
	}
}

// Bytes stronger evidence accounts for are not harvested as a new secret.
func TestHarvestSkipsHeldBytes(t *testing.T) {
	fp := fingerprinter(t)
	rt := secretharvest.NewRuntime(fp)
	authored := fp.Fingerprint("todo-web-client")
	values := rt.Harvest(secretharvest.ContainerRead{
		RootSessionID: "root", Container: ".env",
		Content: []byte("OIDC_CLIENT_ID=todo-web-client\nSESSION_SECRET=zebra-purple-42\n"),
		Held:    func(value secretmatch.SecretFingerprint) bool { return value == authored },
	})
	if len(values) != 1 || values[0].Name != "SESSION_SECRET" {
		t.Fatalf("harvested %+v, want only the unheld binding", values)
	}
	if rt.Has("root", authored) {
		t.Fatal("a held value entered the evidence base")
	}
}

// One byte string has one entry: a container read never replaces a managed
// value or drops its reference.
func TestHarvestKeepsStrongerEvidenceForTheSameBytes(t *testing.T) {
	rt := secretharvest.NewRuntime(fingerprinter(t))
	const secret = "Pw4-generated-value-9"
	const reference = "{{paintedwolf-secret:6f0c7f3e-0d59-4a55-9d64-1b2a3c4d5e6f}}"
	rt.Remember("root", secretmatch.Remembered{
		Secret: secret, Name: "db password", RuleID: secretmatch.ManagedRuleID,
		Title: secretmatch.ManagedRuleTitle, Reference: reference, NonDisclosable: true,
	})
	harvestFile(rt, "root", ".env", "POSTGRES_PASSWORD="+secret+"\n")
	values := rt.ValuesFor("root")
	if len(values) != 1 {
		t.Fatalf("values = %+v", values)
	}
	held := values[0]
	if held.RuleID != secretmatch.ManagedRuleID || !held.NonDisclosable || held.Reference != reference {
		t.Fatalf("container evidence replaced the managed entry: %+v", held)
	}
}

// A project-attributed screen reads only its own project's session trees.
func TestValuesForProjectScopesSessionTrees(t *testing.T) {
	rt := secretharvest.NewRuntime(fingerprinter(t))
	rt.SetProjectResolver(func(root string) string {
		if root == "remembered-root" {
			return "project-a"
		}
		return ""
	})
	rt.Harvest(secretharvest.ContainerRead{RootSessionID: "root-a", ProjectID: "project-a",
		Container: ".env", Content: []byte("A_SECRET=zebra-purple-42\n")})
	rt.Harvest(secretharvest.ContainerRead{RootSessionID: "root-b", ProjectID: "project-b",
		Container: ".env", Content: []byte("B_SECRET=orchard-violet-77\n")})
	rt.Remember("remembered-root", secretmatch.Remembered{Secret: "lantern-copper-51"})
	got := map[string]bool{}
	for _, v := range rt.ValuesForProject("project-a") {
		got[v.Secret()] = true
	}
	if !got["zebra-purple-42"] || !got["lantern-copper-51"] || got["orchard-violet-77"] || len(got) != 2 {
		t.Fatalf("project-a evidence = %v", got)
	}
}

func TestHarvestParsesJSONByKeyPath(t *testing.T) {
	rt := secretharvest.NewRuntime(fingerprinter(t))
	values := harvestFile(rt, "sess", "service-account.json", `{"auth":{"private_key_id":"abcdef1234567890"}}`)
	if len(values) != 1 || values[0].Name != "auth.private_key_id" {
		t.Fatalf("values = %+v", values)
	}
}

// Harvest evidence carries provenance and accepts fingerprint suppression.
func TestMatcherFusesHarvestEvidence(t *testing.T) {
	rt := secretharvest.NewRuntime(fingerprinter(t))
	harvestFile(rt, "root-1", ".env", "SESSION_SECRET=zebra-purple-42\n")

	m := &secretmatch.Matcher{}
	m.SetHarvestSource(func(context.Context) []secretmatch.HarvestedValue {
		out := []secretmatch.HarvestedValue{}
		for _, v := range rt.ValuesFor("root-1") {
			out = append(out, secretmatch.HarvestedValue{
				Name: v.Name, Container: v.Container, Secret: v.Secret(), Fingerprint: v.Fingerprint,
				RuleID: v.RuleID, Title: v.Title, Source: v.Source,
			})
		}
		return out
	})
	hits := m.Screen("payload with zebra-purple-42 inside")
	if len(hits) != 1 || hits[0].RuleID != secretmatch.HarvestRuleID {
		t.Fatalf("hits = %+v", hits)
	}
	if hits[0].VarName != "SESSION_SECRET" || hits[0].Container != ".env" {
		t.Fatalf("provenance missing: %+v", hits[0])
	}
	if got := m.RedactString(context.Background(), "x zebra-purple-42 y"); got != "x [REDACTED] y" {
		t.Fatalf("redacted = %q", got)
	}

	suppressed := hits[0].Fingerprint
	m.SetIgnoredSource(func(context.Context) map[secretmatch.SecretFingerprint]bool {
		return map[secretmatch.SecretFingerprint]bool{suppressed: true}
	})
	if left := m.Screen("payload with zebra-purple-42 inside"); len(left) != 0 {
		t.Fatalf("an active public-value exception still matched: %+v", left)
	}
}

func TestExternalEvidenceSharesTheHarvestGenerationWithoutCopyingValues(t *testing.T) {
	runtime := secretharvest.NewRuntime(nil)
	var generations []uint64
	runtime.OnGrowth(func(root string, generation uint64) {
		if root != "root" {
			t.Errorf("unexpected root %q", root)
		}
		generations = append(generations, generation)
		// Observers run unlocked and may read the evidence.
		_ = runtime.ValuesFor(root)
	})
	runtime.Invalidate("root")
	runtime.Remember("root", secretmatch.Remembered{Secret: "orchard-harvest-value"})
	runtime.Invalidate("root")
	if len(generations) != 3 || generations[0] != 1 || generations[1] != 2 || generations[2] != 3 {
		t.Fatalf("external and harvested evidence clocks diverged: %v", generations)
	}
	if len(runtime.ValuesFor("root")) != 1 {
		t.Fatal("external invalidation duplicated protected values")
	}
}

func harvestedPairs(t *testing.T, container string, content []byte) map[string]string {
	t.Helper()
	pairs, err := secretharvest.ParseContainer(container, content)
	testutil.FailErr(t, "parse "+container, err)
	got := map[string]string{}
	for _, pair := range pairs {
		got[pair.Name] = pair.Value
	}
	return got
}

// The published fields of a JSON credential file occur in ordinary source and
// stay free. Whatever lies below another kind of value is still a secret, and so
// is the same field in a format that has no published ones.
func TestOnlyPublishedTextIsLeftOutOfACredentialFile(t *testing.T) {
	raw, err := config.ReadEmbedded(config.CredentialFiles)
	testutil.FailErr(t, "read catalog", err)
	var catalog struct {
		Fields []string `yaml:"public_fields"`
	}
	testutil.FailErr(t, "decode catalog", yaml.Unmarshal(raw, &catalog))
	for _, field := range catalog.Fields {
		for shape, tc := range map[string]struct {
			value  any
			secret bool
		}{
			"text":           {"orchard-material-value", false},
			"texts":          {[]string{"orchard-material-value"}, false},
			"object":         {map[string]any{"secret": "orchard-material-value"}, true},
			"object in list": {[]any{map[string]any{"secret": "orchard-material-value"}}, true},
		} {
			for _, doc := range []map[string]any{{field: tc.value}, {"outer": map[string]any{field: tc.value}}} {
				content, err := json.Marshal(doc)
				testutil.FailErr(t, "encode", err)
				if got := harvestedPairs(t, "credentials.json", content); (len(got) == 1) != tc.secret {
					t.Errorf("%s as %s in JSON: harvested %v, want a secret: %t", field, shape, got, tc.secret)
				}
				if got := harvestedPairs(t, "config.yaml", []byte(toYAML(t, doc))); len(got) != 1 {
					t.Errorf("%s as %s in YAML: harvested %v, want one", field, shape, got)
				}
			}
		}
	}
}

func toYAML(t *testing.T, doc any) string {
	t.Helper()
	raw, err := yaml.Marshal(doc)
	testutil.FailErr(t, "encode yaml", err)
	return string(raw)
}

// Bytes that are no text do not hide the values around them, and a store the
// host cannot read says so instead of counting as empty.
func TestUnusualBytesNeverHideCredentials(t *testing.T) {
	utf16 := []byte{0xff, 0xfe}
	for _, b := range []byte("API_KEY=orchard-material-value\n") {
		utf16 = append(utf16, b, 0)
	}
	for name, content := range map[string][]byte{
		"zero byte before": []byte("\x00API_KEY=orchard-material-value\n"), "zero byte after": []byte("API_KEY=orchard-material-value\nX=\x00"),
		"not text": []byte("\xff\nAPI_KEY=orchard-material-value\n"), "utf-16": utf16, "utf-16 without mark": utf16[2:],
	} {
		if got := harvestedPairs(t, ".env", content); got["API_KEY"] != "orchard-material-value" {
			t.Errorf("%s: harvested %q", name, got)
		}
	}
	if _, err := secretharvest.ParseContainer("release.p12", []byte("alias=orchard-store-bytes")); !errors.Is(err, secretharvest.ErrNotReadable) {
		t.Errorf("key store: error = %v, want ErrNotReadable", err)
	}
}

// The body of a private key is a secret wherever a credential file holds it. A
// certificate beside it and the format line shared by many keys are not.
func TestPrivateKeyBodiesAreHarvested(t *testing.T) {
	line := func(fill string) string { return strings.Repeat(fill, 64/len(fill)) }
	key := "-----BEGIN PRIVATE KEY-----\n" + line("form") + "\n" + line("body") + "\n" + line("tail") + "\n-----END PRIVATE KEY-----\n"
	certificate := "-----BEGIN CERTIFICATE-----\n" + line("cert") + "\n-----END CERTIFICATE-----\n"
	short := "-----BEGIN PRIVATE KEY-----\n" + line("only") + "\n-----END PRIVATE KEY-----\n"
	for container, content := range map[string]string{
		"server.pem": certificate + key + short, "id_ed25519.pub": key + short, ".env": "TLS_KEY=\"" + key + "\"\n" + short,
	} {
		pairs, err := secretharvest.ParseContainer(container, []byte(content))
		testutil.FailErr(t, "parse "+container, err)
		var got []string
		for _, pair := range pairs {
			got = append(got, pair.Value)
		}
		if want := []string{line("body"), line("tail"), line("only")}; !slices.Equal(got, want) {
			t.Errorf("%s: harvested %q, want %q", container, got, want)
		}
	}
	if got := harvestedPairs(t, "id_ed25519.pub", []byte("ssh-ed25519 "+line("AAAA")+"= someone@example.test\n")); len(got) != 0 {
		t.Errorf("public key harvested %q", got)
	}
}
