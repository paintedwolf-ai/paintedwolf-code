package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/lycaon/lycaon/internal/pythonruntime"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "portable-python-artifact: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	fs := flag.NewFlagSet("portable-python-artifact", flag.ContinueOnError)
	mode := fs.String("mode", "stage", "select, fetch, stage, verify, stage-image, verify-image, stage-bundle, verify-bundle, identity, or resolve")
	manifestPath := fs.String("manifest", "", "path to bundled-manifest.yaml (defaults to embedded)")
	descriptor := fs.String("descriptor", "", "local path or HTTPS URL to PY07 release descriptor JSON")
	tag := fs.String("tag", "", "authenticated PY07 release tag")
	license := fs.String("license", "", "reviewed license for a selected release without a declaration")
	expectedCommit := fs.String("expected-commit", "", "expected 40-char PY07 producer git commit")
	root := fs.String("root", "", "engine stage root directory")
	imageDir := fs.String("image-dir", "", "explicit staged image directory for verify-bundle")
	engineDir := fs.String("engine-dir", "", "explicit staged native engine directory for verify-bundle")
	cacheDir := fs.String("cache-dir", "", "local cache directory for fetched native engine artifacts")
	imageSource := fs.String("image-source", "", "optional path/URL to checked-hash .pyc image tarball or directory")
	artifactDir := fs.String("artifact-dir", "", "optional local directory containing retained producer artifacts")
	target := fs.String("target", "", "bundle target triple (e.g. aarch64-apple-darwin, x86_64-unknown-linux-gnu)")
	buildIdentity := fs.String("build-identity", "", "optional base64-encoded build identity to verify staged engine against")
	goos := fs.String("goos", runtime.GOOS, "target GOOS")
	goarch := fs.String("goarch", runtime.GOARCH, "target GOARCH")
	if err := fs.Parse(args); err != nil {
		return err
	}

	if strings.TrimSpace(*artifactDir) != "" {
		_ = os.Setenv(pythonruntime.EnvArtifactDir, strings.TrimSpace(*artifactDir))
	}

	resolvedGOOS, resolvedGOARCH := *goos, *goarch
	if strings.TrimSpace(*target) != "" {
		var err error
		resolvedGOOS, resolvedGOARCH, err = pythonruntime.EnginePlatformForTarget(*target)
		if err != nil {
			return err
		}
	}

	ctx := context.Background()
	switch *mode {
	case "select":
		return selectRelease(ctx, pythonruntime.SelectEngineReleaseRequest{
			DescriptorSource: *descriptor,
			Tag:              *tag,
			ExpectedCommit:   *expectedCommit,
			License:          *license,
			ManifestPath:     *manifestPath,
		})

	case "fetch", "resolve":
		m, err := loadManifest(*manifestPath)
		if err != nil {
			return err
		}
		outDir := strings.TrimSpace(*cacheDir)
		if outDir == "" {
			return fmt.Errorf("-cache-dir is required for %s mode", *mode)
		}
		platformDir := filepath.Join(outDir, m.Engine.Version, resolvedGOOS+"-"+resolvedGOARCH)
		dir, err := pythonruntime.FetchEngineArtifact(ctx, m, resolvedGOOS, resolvedGOARCH, platformDir, nil)
		if err != nil {
			return err
		}
		fmt.Println(dir)
		return nil

	case "stage":
		m, err := loadManifest(*manifestPath)
		if err != nil {
			return err
		}
		if strings.TrimSpace(*root) == "" {
			return fmt.Errorf("-root is required for stage mode")
		}
		srcDir := strings.TrimSpace(*cacheDir)
		if srcDir == "" {
			return fmt.Errorf("-cache-dir is required for stage mode")
		}
		art, err := m.ArtifactForPlatform(resolvedGOOS, resolvedGOARCH)
		if err != nil {
			return err
		}
		if _, statErr := os.Stat(filepath.Join(srcDir, art.LibraryName)); statErr != nil {
			srcDir = filepath.Join(srcDir, m.Engine.Version, resolvedGOOS+"-"+resolvedGOARCH)
		}
		libPath, err := pythonruntime.StageEngineArtifact(ctx, m, srcDir, *root, resolvedGOOS, resolvedGOARCH)
		if err != nil {
			return err
		}
		fmt.Println(libPath)
		return nil

	case "verify":
		m, err := loadManifestWithIdentity(*manifestPath, *buildIdentity)
		if err != nil {
			return err
		}
		if strings.TrimSpace(*root) == "" {
			return fmt.Errorf("-root is required for verify mode")
		}
		libPath, err := pythonruntime.VerifyStagedEngineArtifact(ctx, m, *root, resolvedGOOS, resolvedGOARCH)
		if err != nil {
			return err
		}
		fmt.Println(libPath)
		return nil

	case "stage-image":
		m, err := loadManifest(*manifestPath)
		if err != nil {
			return err
		}
		if strings.TrimSpace(*root) == "" {
			return fmt.Errorf("-root is required for stage-image mode")
		}
		imgDir, err := pythonruntime.StageImageArtifact(ctx, m, *imageSource, *root, *artifactDir, nil)
		if err != nil {
			return err
		}
		fmt.Println(imgDir)
		return nil

	case "verify-image":
		m, err := loadManifest(*manifestPath)
		if err != nil {
			return err
		}
		if strings.TrimSpace(*root) == "" {
			return fmt.Errorf("-root is required for verify-image mode")
		}
		imgDir, err := pythonruntime.VerifyStagedImageArtifact(m, *root)
		if err != nil {
			return err
		}
		fmt.Println(imgDir)
		return nil

	case "stage-bundle":
		return stageBundle(ctx, bundleStagePaths{
			manifest: *manifestPath, root: *root, cache: *cacheDir, imageSource: *imageSource, artifactDir: *artifactDir,
		}, resolvedGOOS, resolvedGOARCH)

	case "verify-bundle":
		return verifyBundle(ctx, *manifestPath, *root, *imageDir, *engineDir, resolvedGOOS, resolvedGOARCH, *buildIdentity)

	case "identity":
		m, err := loadManifest(*manifestPath)
		if err != nil {
			return err
		}
		encoded, err := m.EncodedBuildIdentity(resolvedGOOS, resolvedGOARCH)
		if err != nil {
			return err
		}
		fmt.Println(encoded)
		return nil

	default:
		return fmt.Errorf("unsupported mode %q", *mode)
	}
}

type bundleStagePaths struct {
	manifest, root, cache, imageSource, artifactDir string
}

func stageBundle(ctx context.Context, opts bundleStagePaths, resolvedGOOS, resolvedGOARCH string) error {
	m, err := loadManifest(opts.manifest)
	if err != nil {
		return err
	}
	if strings.TrimSpace(opts.root) == "" {
		return fmt.Errorf("-root is required for stage-bundle mode")
	}
	outCache := strings.TrimSpace(opts.cache)
	if outCache == "" {
		return fmt.Errorf("-cache-dir is required for stage-bundle mode")
	}
	art, err := m.ArtifactForPlatform(resolvedGOOS, resolvedGOARCH)
	if err != nil {
		return err
	}
	parentDir := filepath.Join(opts.root, "portable-python")
	if err := os.MkdirAll(parentDir, 0o755); err != nil {
		return fmt.Errorf("create bundle stage parent dir %s: %w", parentDir, err)
	}
	stagingRoot, err := os.MkdirTemp(parentDir, ".bundle-staging-*")
	if err != nil {
		return fmt.Errorf("create bundle staging temp dir: %w", err)
	}
	defer func() {
		_ = os.RemoveAll(stagingRoot)
	}()

	// 1. Prepare and verify checked-hash CPython 3.12 .pyc image in stagingRoot.
	if _, err := pythonruntime.StageImageArtifact(ctx, m, opts.imageSource, stagingRoot, opts.artifactDir, nil); err != nil {
		return err
	}
	// 2. Obtain, prepare, and verify native AOT engine shared library in stagingRoot.
	engineSrc := outCache
	if _, statErr := os.Stat(filepath.Join(engineSrc, art.LibraryName)); statErr != nil {
		platformDir := filepath.Join(outCache, m.Engine.Version, resolvedGOOS+"-"+resolvedGOARCH)
		engineSrc, err = pythonruntime.FetchEngineArtifact(ctx, m, resolvedGOOS, resolvedGOARCH, platformDir, nil)
		if err != nil {
			return err
		}
	}
	if _, err := pythonruntime.StageEngineArtifact(ctx, m, engineSrc, stagingRoot, resolvedGOOS, resolvedGOARCH); err != nil {
		return err
	}
	// 3. Commit both verified directories together so a failed fetch or verification never leaves a mixed pair.
	if err := replaceBundlePairAtomic(
		parentDir,
		pythonruntime.StagedImageDir(stagingRoot), pythonruntime.StagedImageDir(opts.root),
		pythonruntime.StagedEngineDir(stagingRoot), pythonruntime.StagedEngineDir(opts.root),
	); err != nil {
		return err
	}
	imgDir, err := pythonruntime.VerifyStagedImageArtifact(m, opts.root)
	if err != nil {
		return err
	}
	libPath, err := pythonruntime.VerifyStagedEngineArtifact(ctx, m, opts.root, resolvedGOOS, resolvedGOARCH)
	if err != nil {
		return err
	}
	fmt.Println(imgDir)
	fmt.Println(libPath)
	return nil
}

func replaceBundlePairAtomic(parentDir, stagedImg, dstImg, stagedEng, dstEng string) error {
	backupRoot, err := os.MkdirTemp(parentDir, ".bundle-backup-*")
	if err != nil {
		return fmt.Errorf("create bundle backup dir: %w", err)
	}
	defer func() {
		_ = os.RemoveAll(backupRoot)
	}()

	imgBackup := filepath.Join(backupRoot, "image")
	engBackup := filepath.Join(backupRoot, "engine")

	hadImg, err := moveIfPresent(dstImg, imgBackup)
	if err != nil {
		return fmt.Errorf("backup existing staged image %s: %w", dstImg, err)
	}
	if err := os.Rename(stagedImg, dstImg); err != nil {
		if hadImg {
			_ = os.Rename(imgBackup, dstImg)
		}
		return fmt.Errorf("commit staged image %s: %w", dstImg, err)
	}

	hadEng, err := moveIfPresent(dstEng, engBackup)
	if err != nil {
		_ = os.RemoveAll(dstImg)
		if hadImg {
			_ = os.Rename(imgBackup, dstImg)
		}
		return fmt.Errorf("backup existing staged engine %s: %w", dstEng, err)
	}
	if err := os.Rename(stagedEng, dstEng); err != nil {
		if hadEng {
			_ = os.Rename(engBackup, dstEng)
		}
		_ = os.RemoveAll(dstImg)
		if hadImg {
			_ = os.Rename(imgBackup, dstImg)
		}
		return fmt.Errorf("commit staged engine %s: %w", dstEng, err)
	}
	return nil
}

func moveIfPresent(src, dst string) (bool, error) {
	if _, err := os.Stat(src); err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	if err := os.Rename(src, dst); err != nil {
		return false, err
	}
	return true, nil
}

func verifyBundle(ctx context.Context, manifest, root, imageDir, engineDir, resolvedGOOS, resolvedGOARCH, buildIdentity string) error {
	m, err := loadManifestWithIdentity(manifest, buildIdentity)
	if err != nil {
		return err
	}
	explicitImg, explicitEng := strings.TrimSpace(imageDir), strings.TrimSpace(engineDir)
	if explicitImg != "" || explicitEng != "" {
		if explicitImg == "" || explicitEng == "" {
			return fmt.Errorf("-image-dir and -engine-dir must both be set together for verify-bundle mode")
		}
		if err := pythonruntime.VerifyStagedImageDir(m, explicitImg); err != nil {
			return err
		}
		libPath, err := pythonruntime.VerifyEngineDir(ctx, m, explicitEng, resolvedGOOS, resolvedGOARCH, nil)
		if err != nil {
			return err
		}
		fmt.Println(explicitImg)
		fmt.Println(libPath)
		return nil
	}
	if strings.TrimSpace(root) == "" {
		return fmt.Errorf("-root is required for verify-bundle mode")
	}
	imgDir, err := pythonruntime.VerifyStagedImageArtifact(m, root)
	if err != nil {
		return err
	}
	libPath, err := pythonruntime.VerifyStagedEngineArtifact(ctx, m, root, resolvedGOOS, resolvedGOARCH)
	if err != nil {
		return err
	}
	fmt.Println(imgDir)
	fmt.Println(libPath)
	return nil
}

func loadManifestWithIdentity(path, buildIdentity string) (*pythonruntime.BundledEngineManifest, error) {
	m, err := loadManifest(path)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(buildIdentity) != "" {
		return pythonruntime.ManifestWithEngineBuildIdentity(m, buildIdentity)
	}
	return m, nil
}

func loadManifest(path string) (*pythonruntime.BundledEngineManifest, error) {
	if strings.TrimSpace(path) != "" {
		return pythonruntime.LoadBundledEngineManifestFile(path)
	}
	return pythonruntime.LoadBundledEngineManifest()
}

func selectRelease(ctx context.Context, request pythonruntime.SelectEngineReleaseRequest) error {
	if strings.TrimSpace(request.ManifestPath) == "" {
		return fmt.Errorf("-manifest is required for select mode")
	}
	m, err := pythonruntime.SelectEngineRelease(ctx, request)
	if err != nil {
		return err
	}
	fmt.Printf("selected portable-python native engine %s (tag=%s commit=%s)\n", m.Engine.Version, m.Selection.Tag, m.Selection.ProducerCommit)
	return nil
}
