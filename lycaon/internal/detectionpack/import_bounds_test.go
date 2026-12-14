package detectionpack

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestImportBoundsNoPartialInstall(t *testing.T) {
	t.Parallel()

	assertNoInstalledPack := func(t *testing.T, cfg, packID string) {
		t.Helper()
		deviceRoot := DevicePacksDir(cfg)
		entries, err := os.ReadDir(deviceRoot)
		if os.IsNotExist(err) {
			return
		}
		testutil.FailErr(t, "readdir device packs", err)
		for _, e := range entries {
			if e.Name() == packID || strings.HasPrefix(e.Name(), ".import-") {
				t.Fatalf("unexpected partial installation artifact %q", e.Name())
			}
		}
	}

	t.Run("T4 rejects oversized pack.yaml without partial install", func(t *testing.T) {
		t.Parallel()
		cfg := t.TempDir()
		src := filepath.Join(t.TempDir(), "src")
		writeMinimalPack(t, src, "big-manifest", map[string]string{"hit": goodRule("Hit")})
		oversized := "id: big-manifest\nlabel: L\ndescription: D\n# " + strings.Repeat("x", maxFileBytes)
		testutil.FailErr(t, "write big pack.yaml", os.WriteFile(filepath.Join(src, PackManifestFile), []byte(oversized), 0o600))

		_, err := ImportPack(cfg, shippedPacks(t), ImportRequest{SourcePath: src})
		if !errors.Is(err, ErrPackInvalid) || !strings.Contains(err.Error(), "64 KiB") {
			t.Fatalf("err = %v, want ErrPackInvalid (64 KiB)", err)
		}
		assertNoInstalledPack(t, cfg, "big-manifest")
	})

	t.Run("T4 rejects oversized fixtures.yaml without partial install", func(t *testing.T) {
		t.Parallel()
		cfg := t.TempDir()
		src := filepath.Join(t.TempDir(), "src")
		writeMinimalPack(t, src, "big-fixtures", map[string]string{"hit": goodRule("Hit")})
		oversized := "# " + strings.Repeat("y", maxFileBytes)
		testutil.FailErr(t, "write big fixtures.yaml", os.WriteFile(filepath.Join(src, PackFixturesFile), []byte(oversized), 0o600))

		_, err := ImportPack(cfg, shippedPacks(t), ImportRequest{SourcePath: src})
		if !errors.Is(err, ErrPackInvalid) || !strings.Contains(err.Error(), "64 KiB") {
			t.Fatalf("err = %v, want ErrPackInvalid (64 KiB)", err)
		}
		assertNoInstalledPack(t, cfg, "big-fixtures")
	})

	t.Run("T4 rejects oversized total pack on commit without partial install", func(t *testing.T) {
		t.Parallel()
		cfg := t.TempDir()
		src := filepath.Join(t.TempDir(), "src")
		writeMinimalPack(t, src, "big-total", map[string]string{"hit": goodRule("Hit")})
		n := (maxPackBytes / (maxFileBytes / 2)) + 2
		for i := 0; i < n; i++ {
			body := strings.ReplaceAll(goodRule("R"), "33333333-3333-4333-8333-333333333331", fakeUUID(i+700))
			pad := strings.Repeat("#", maxFileBytes/2-len(body))
			testutil.FailErr(t, "write padded rule", os.WriteFile(filepath.Join(src, "rules", "p"+itoa(i)+".yml"), []byte(body+"\n"+pad), 0o600))
		}

		_, err := ImportPack(cfg, shippedPacks(t), ImportRequest{SourcePath: src})
		if !errors.Is(err, ErrPackInvalid) || !strings.Contains(err.Error(), "4 MiB") {
			t.Fatalf("err = %v, want ErrPackInvalid (4 MiB)", err)
		}
		assertNoInstalledPack(t, cfg, "big-total")
	})

	t.Run("writeStageFile rejects oversized byte slice", func(t *testing.T) {
		t.Parallel()
		dst := filepath.Join(t.TempDir(), "out.yml")
		if err := writeStageFile(dst, []byte(strings.Repeat("z", maxFileBytes+1))); !errors.Is(err, ErrPackInvalid) {
			t.Fatalf("writeStageFile(oversized) = %v, want ErrPackInvalid", err)
		}
		if _, err := os.Stat(dst); !os.IsNotExist(err) {
			t.Fatalf("dst should not exist after rejected write, stat err = %v", err)
		}
	})

	t.Run("T4 installs exact validated snapshot even if source mutates before commit", func(t *testing.T) {
		t.Parallel()
		cfg := t.TempDir()
		src := filepath.Join(t.TempDir(), "src")
		originalRule := goodRule("Validated")
		writeMinimalPack(t, src, "snapshot-pack", map[string]string{"hit": originalRule})
		originalManifest, err := os.ReadFile(filepath.Join(src, PackManifestFile))
		testutil.FailErr(t, "read original manifest", err)

		tampered := false
		_, err = importPackWithHook(cfg, shippedPacks(t), ImportRequest{SourcePath: src}, func() error {
			tampered = true
			// Mutate both pack.yaml and the rule file after validation/collection and before commit.
			if err := os.WriteFile(filepath.Join(src, PackManifestFile), []byte("id: tampered-pack\nlabel: Evil\ndescription: Swapped\n"), 0o600); err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(src, "rules", "hit.yml"), []byte(strings.Repeat("X", maxFileBytes+1024)), 0o600)
		})
		testutil.FailErr(t, "importPackWithHook", err)
		if !tampered {
			t.Fatal("beforeCommit hook did not run")
		}

		installedManifest, err := os.ReadFile(filepath.Join(DevicePacksDir(cfg), "snapshot-pack", PackManifestFile))
		testutil.FailErr(t, "read installed manifest", err)
		if string(installedManifest) != string(originalManifest) {
			t.Fatalf("installed manifest = %q, want original validated snapshot %q", string(installedManifest), string(originalManifest))
		}
		installedRule, err := os.ReadFile(filepath.Join(DevicePacksDir(cfg), "snapshot-pack", "rules", "hit.yml"))
		testutil.FailErr(t, "read installed rule", err)
		if string(installedRule) != originalRule {
			t.Fatalf("installed rule mutated after validation: got %d bytes, want exact validated snapshot", len(installedRule))
		}
	})

	t.Run("T4 valid pack imports cleanly alongside bounds", func(t *testing.T) {
		t.Parallel()
		cfg := t.TempDir()
		src := filepath.Join(t.TempDir(), "src")
		writeMinimalPack(t, src, "valid-bounded", map[string]string{"hit": goodRule("Hit")})
		res, err := ImportPack(cfg, shippedPacks(t), ImportRequest{SourcePath: src})
		testutil.FailErr(t, "ImportPack valid", err)
		if res.Pack.ID != "valid-bounded" || len(res.Pack.Rules) != 1 {
			t.Fatalf("unexpected imported pack: %+v", res.Pack)
		}
	})

	t.Run("T4/#443 rejects relative, non-directory, and symlinked source roots", func(t *testing.T) {
		t.Parallel()
		cfg := t.TempDir()
		realSrc := filepath.Join(t.TempDir(), "real-pack")
		writeMinimalPack(t, realSrc, "root-check", map[string]string{"hit": goodRule("Hit")})

		// Relative source root.
		if _, err := ImportPack(cfg, shippedPacks(t), ImportRequest{SourcePath: "relative/pack"}); !errors.Is(err, ErrPackInvalid) || !strings.Contains(err.Error(), "must be absolute") {
			t.Fatalf("relative source err = %v, want ErrPackInvalid (must be absolute)", err)
		}

		// Non-directory source root (regular file).
		fileSrc := filepath.Join(t.TempDir(), "not-a-dir")
		testutil.FailErr(t, "write file", os.WriteFile(fileSrc, []byte("x"), 0o600))
		if _, err := ImportPack(cfg, shippedPacks(t), ImportRequest{SourcePath: fileSrc}); !errors.Is(err, ErrPackInvalid) || !strings.Contains(err.Error(), "existing directory") {
			t.Fatalf("file source err = %v, want ErrPackInvalid (existing directory)", err)
		}

		// Symlinked source root (both bare and with trailing separator).
		linkSrc := filepath.Join(t.TempDir(), "link-pack")
		testutil.FailErr(t, "symlink source root", os.Symlink(realSrc, linkSrc))
		for _, candidate := range []string{linkSrc, linkSrc + string(os.PathSeparator)} {
			if _, err := ImportPack(cfg, shippedPacks(t), ImportRequest{SourcePath: candidate}); !errors.Is(err, ErrPackInvalid) || !strings.Contains(err.Error(), "must not be a symlink") {
				t.Fatalf("symlink source %q err = %v, want ErrPackInvalid (must not be a symlink)", candidate, err)
			}
		}
		assertNoInstalledPack(t, cfg, "root-check")
	})
}
