package protectedpath

import (
	"sync"
	"testing"
)

func scalarIsCredentialFile(path string) bool {
	return MatchPathGlobs(credentialCatalog.Files, path) && !MatchPathGlobs(credentialCatalog.Templates, path)
}

func TestCredentialExamplesRequireExactSuffix(t *testing.T) {
	for _, dir := range []string{"", "config/", "@web/"} {
		for _, suffix := range []string{"", " ", "\t"} {
			name := dir + ".env.example" + suffix
			if IsCredentialFile(name) != (suffix != "") {
				t.Errorf("unexpected credential classification for %q", name)
			}
		}
	}
}

func TestCompiledCredentialClassifierMatchesScalarReference(t *testing.T) {
	if got := staticRuleSetCompilations.Load(); got != 3 {
		t.Fatalf("static rule-set compilations = %d, want 3 (files, folders, templates)", got)
	}
	paths := []string{
		"",
		"   ",
		".",
		"/",
		"@",
		"@/",
		"@web",
		"@web/.env",
		"@web/.env.example",
		".env",
		".env.local",
		".env.production",
		".env.example",
		".env.sample",
		".env.template",
		".env.dist",
		".env.example.local",
		".env.sample.json",
		"certs/server.pem",
		"certs/server.pem.example",
		"id_rsa",
		"keys/id_rsa_deploy",
		"keys/id_ed25519.pub",
		"keys/id_ecdsa_backup",
		".ssh/config",
		"home/.ssh/authorized_keys",
		"home/.ssh/nested/plain",
		".aws/credentials",
		"ops/.aws/nested/config",
		"dir/.aws",
		".kube/config",
		"clusters/.kube/prod/token",
		".config/gcloud/application_default_credentials.json",
		"user/.config/gcloud/configurations/config_default",
		".azure/accessTokens.json",
		".docker/config.json",
		".npmrc",
		"packages/ui/.npmrc",
		".pypirc",
		".netrc",
		"../.netrc",
		"sub/../.env",
		"/abs/path/.env.local",
		"node_modules/pkg/.env",
		"dist/bundle/.npmrc",
		"worktrees/linked-branch/.env.staging",
		"src/deep/pkg/code.go",
		"dir with spaces/.env.secret",
		"weird[name]/.npmrc",
	}

	for _, p := range paths {
		got := IsCredentialFile(p)
		want := scalarIsCredentialFile(p)
		if got != want {
			t.Fatalf("IsCredentialFile(%q) = %v, scalar = %v", p, got, want)
		}
		candidate, ok := prepareCredentialCandidate(p)
		if gotFile, wantFile := ok && compiledCredentialFiles.MatchCandidate(candidate), MatchPathGlobs(credentialCatalog.Files, p); gotFile != wantFile {
			t.Fatalf("compiled credential match for %q = %v, scalar = %v", p, gotFile, wantFile)
		}
		if gotTmpl, wantTmpl := ok && compiledCredentialTemplates.MatchCandidate(candidate), MatchPathGlobs(credentialCatalog.Templates, p); gotTmpl != wantTmpl {
			t.Fatalf("compiled template match for %q = %v, scalar = %v", p, gotTmpl, wantTmpl)
		}
	}

	allocs := testing.AllocsPerRun(100, func() { IsCredentialFile("packages/service/.env") })
	// Normalization and one shared segmentation each allocate for this path.
	if allocs > 2 {
		t.Fatalf("credential classification allocations = %v, want at most two", allocs)
	}

	// Concurrent callers share the immutable compiled rule sets without recompiling.
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for _, p := range paths {
				if IsCredentialFile(p) != scalarIsCredentialFile(p) {
					t.Errorf("concurrent mismatch on %q", p)
				}
			}
		}()
	}
	wg.Wait()

	if got := staticRuleSetCompilations.Load(); got != 3 {
		t.Fatalf("static rule sets recompiled under concurrency: %d", got)
	}
}

func BenchmarkIsCredentialFile(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		if !IsCredentialFile("packages/service/.env") {
			b.Fatal("credential path was not classified")
		}
	}
}
