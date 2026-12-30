package sessions

import (
	"crypto/rand"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func custodyToken(label string) string {
	var buf [12]byte
	if _, err := rand.Read(buf[:]); err != nil {
		panic(err)
	}
	return "CUSTODY_CANARY_" + label + "_" + hex.EncodeToString(buf[:])
}

// A path or a link that leaves the project root is never read, and a step that
// holds one leaves the root unready until the next admission reads it again.
func TestCredentialIndexNeverReadsOutsideItsRoot(t *testing.T) {
	ctx := t.Context()
	files := credentialFilesFixture(t)
	root := attachCredentialRoot(t, files)

	outsideDir := t.TempDir()
	inRootCanaryV1 := custodyToken("inroot_v1")
	inRootCanaryV2 := custodyToken("inroot_v2")
	outsideCanary := custodyToken("outside")

	inRootEnv := filepath.Join(root, ".env")
	outsideEnv := filepath.Join(outsideDir, ".env")
	testutil.FailErr(t, "write in-root .env", os.WriteFile(inRootEnv, []byte("INROOT_KEY="+inRootCanaryV1+"\n"), 0o600))
	testutil.FailErr(t, "write outside .env", os.WriteFile(outsideEnv, []byte("OUTSIDE_KEY="+outsideCanary+"\n"), 0o600))
	testutil.FailErr(t, "create symlink to outside .env", os.Symlink(outsideEnv, filepath.Join(root, ".env.local")))

	// Initial admission captures in-root canary and ignores the symlinked outside file.
	testutil.FailErr(t, "initial admission", awaitCredentials(ctx, files))
	initial := files.harvest.FileValues("proj-1")
	if len(initial) != 1 || initial[0].Secret() != inRootCanaryV1 {
		t.Fatalf("initial admission mismatch: count=%d (must contain only in-root canary, never outside symlink)", len(initial))
	}

	files.index.mu.Lock()
	credRoot := files.index.roots["proj-1\x00r1"]
	files.index.mu.Unlock()
	if credRoot == nil {
		t.Fatalf("expected admitted credentialRoot for proj-1/r1")
	}
	escapePaths := []string{
		"..",
		"../outside/.env",
		"nested/../../outside/.env",
		outsideEnv,
	}
	for _, escapePath := range escapePaths {
		err := files.index.apply(ctx, credRoot, credentialStep{paths: []string{escapePath}})
		if err == nil {
			t.Fatalf("a step for %q outside the root was accepted", escapePath)
		}
	}

	// Outside canary must never have entered harvested evidence.
	for _, v := range files.harvest.AllValues() {
		if v.Secret() == outsideCanary {
			t.Fatalf("outside-root canary bytes entered credential harvest")
		}
	}

	// Mixed step (valid in-root .env update + escaping path) fails closed,
	// marks root unready, and the next admission barrier reconciles fresh in-root evidence.
	testutil.FailErr(t, "rotate in-root .env", os.WriteFile(inRootEnv, []byte("INROOT_KEY="+inRootCanaryV2+"\n"), 0o600))
	mixed := credentialStep{paths: []string{".env", "../escape/.env"}}
	err := files.index.apply(ctx, credRoot, mixed)
	if err == nil {
		t.Fatal("a step with one path outside the root was accepted")
	}
	files.index.mu.Lock()
	files.index.settle(credRoot, mixed, err)
	ready := credRoot.ready
	files.index.mu.Unlock()
	if ready {
		t.Fatal("credential index stayed ready after a path escaped its root")
	}

	// Next admission barrier reconciles the unready root and captures the rotated in-root canary.
	testutil.FailErr(t, "post-escape admission reconciliation", awaitCredentials(ctx, files))
	sawV2 := false
	for _, v := range files.harvest.FileValues("proj-1") {
		if v.Secret() == outsideCanary {
			t.Fatalf("after reconciliation: outside-root canary entered harvest")
		}
		if v.Secret() == inRootCanaryV2 && !v.Retired {
			sawV2 = true
		}
	}
	if !sawV2 {
		t.Fatalf("admission did not reconcile rotated in-root credential evidence after escape refusal")
	}
}
