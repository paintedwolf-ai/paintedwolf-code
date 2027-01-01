package command

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/llm/providerwire"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/visual"
	"github.com/lycaon/lycaon/pkg/api"
)

// SnapshotCaptureResult describes a captured native GUI application screenshot.
type SnapshotCaptureResult struct {
	Surface   string `json:"surface"`
	Format    string `json:"format"`
	Width     int    `json:"width"`
	Height    int    `json:"height"`
	SizeBytes int64  `json:"size_bytes"`
	Caption   string `json:"caption,omitempty"`
}

const (
	snapshotEnvScale = "APP_SNAPSHOT_SCALE"
	snapshotEnvView  = "APP_SNAPSHOT_VIEW"
)

// noteSnapshotProgramRunning says what a snapshot program that has not exited
// has left at the path it was given.
func noteSnapshotProgramRunning(tctx tools.ToolContext, handle, envVar, path string) {
	if tctx.Effects.Out == nil {
		return
	}
	info, err := os.Stat(path)
	written := err == nil && info.Size() > 0
	tctx.Effects.Out.WithLock(func(out *tools.ToolInvocationOut) {
		out.Facts = out.Facts.WithFeedback(policycode.SnapshotProgramRunning, map[string]any{
			"snapshot_program_running": true, "snapshot_written": written, "env_var": envVar, "path": path, "live_command_handles": []string{handle},
		}, nil)
	})
}

func runCommandSnapshotCapture(
	ctx context.Context,
	registry *bgprocess.Registry,
	tracker *CommandFailureTracker,
	runner *hostcmd.Runner,
	boundary *sandbox.Boundary,
	args map[string]any,
	tctx tools.ToolContext,
	extraWriteRoots []string,
	toolName string,
) (RunOutcome, error) {
	if toolName != toolcontract.ToolCommand {
		return RunOutcome{}, toolrejection.RejectInvalidArguments(policycode.ToolArgsInvalid, map[string]any{"reason": "snapshot_capture_is_command_only"})
	}
	if field := tools.CommandCaptureConflict(args, tools.CommandSnapshotCapture); field != "" {
		return RunOutcome{}, toolrejection.RejectInvalidArguments(policycode.ToolArgsInvalid, map[string]any{"reason": "snapshot_capture_incompatible", "field": field})
	}

	cfg, _ := args["snapshot_capture"].(map[string]any)
	envVar := "APP_SNAPSHOT"
	if v, ok := cfg["env_var"].(string); ok && strings.TrimSpace(v) != "" {
		envVar = strings.TrimSpace(v)
	}
	if envVar == snapshotEnvScale || envVar == snapshotEnvView {
		return RunOutcome{}, toolrejection.RejectInvalidArguments(policycode.ToolArgsInvalid, map[string]any{
			"reason":  "snapshot_capture_reserved_env_var",
			"field":   "snapshot_capture.env_var",
			"env_var": envVar,
		})
	}
	scale := 2.0
	if v, ok := cfg["scale"].(float64); ok && v > 0 {
		scale = v
	}
	view, _ := cfg["view"].(string)
	caption, _ := cfg["caption"].(string)
	caption = strings.TrimSpace(caption)
	if caption == "" {
		caption = "Native app snapshot"
	}

	scratchDir := strings.TrimSpace(tctx.Host.SessionScratchDir)
	tempScratch := scratchDir == ""
	if tempScratch {
		scratchDir = os.TempDir()
	}
	outFileName := fmt.Sprintf("snapshot-%s.png", uuid.NewString())
	outPath := filepath.Join(scratchDir, outFileName)
	if tempScratch {
		// Session scratch already rides its dedicated confinement lane.
		extraWriteRoots = append(extraWriteRoots, filepath.Dir(outPath))
	}

	childEnv := make(map[string]any)
	if existingEnv, ok := args["env"].(map[string]any); ok {
		for k, v := range existingEnv {
			childEnv[k] = v
		}
	}
	childEnv[envVar] = outPath
	childEnv[snapshotEnvScale] = fmt.Sprintf("%.1f", scale)
	if strings.TrimSpace(view) != "" {
		childEnv[snapshotEnvView] = strings.TrimSpace(view)
	}

	argsCopy := make(map[string]any, len(args))
	for k, v := range args {
		argsCopy[k] = v
	}
	argsCopy["env"] = childEnv
	delete(argsCopy, "snapshot_capture")

	outcome, err := runCommandForeground(
		ctx, registry, tracker, runner, boundary, argsCopy, tctx,
		WaitBudget(argsCopy), true, extraWriteRoots, toolName,
	)
	if err != nil {
		return RunOutcome{}, err
	}
	if !outcome.Finished {
		noteSnapshotProgramRunning(tctx, outcome.Handle, envVar, outPath)
		return outcome, nil
	}
	if outcome.Snapshot.ExitCode != 0 || outcome.Snapshot.TerminationReason != bgprocess.TerminationExited {
		return outcome, nil
	}

	f, err := fseffect.OpenRead(fseffect.Location{Root: filepath.Dir(outPath), Rel: filepath.Base(outPath)})
	if err != nil {
		return RunOutcome{}, toolrejection.RejectInvalidArguments(policycode.SnapshotFileNotProduced, map[string]any{
			"path":    outPath,
			"env_var": envVar,
			"reason":  "snapshot_file_missing_on_zero_exit",
		})
	}
	defer func() { _ = f.Close() }()

	rawBytes, err := io.ReadAll(io.LimitReader(f, visual.MaxRasterBytes().Int64()))
	if err != nil || len(rawBytes) == 0 {
		return RunOutcome{}, toolrejection.RejectInvalidArguments(policycode.SnapshotFileNotProduced, map[string]any{
			"path":    outPath,
			"env_var": envVar,
			"reason":  "snapshot_file_missing_on_zero_exit",
		})
	}

	cfgImg, format, err := image.DecodeConfig(bytes.NewReader(rawBytes))
	if err != nil {
		format = "png"
	}

	mime := "image/" + format
	if format == "jpg" {
		mime = "image/jpeg"
	}
	norm, err := providerwire.NormalizeImageBytes(rawBytes, mime, visual.MaxRasterBytes())
	if err != nil {
		return RunOutcome{}, &toolrejection.ToolReject{
			Code: policycode.ImageCorrupted,
			Data: map[string]any{
				"path":             outPath,
				"format":           format,
				"rejection_reason": err.Error(),
			},
		}
	}

	if tctx.Effects.Out == nil {
		tctx.Effects.Out = &tools.ToolInvocationOut{}
	}
	tctx.Effects.Out.Visual = &tools.VisualCapture{
		Mime:      norm.Mime,
		Bytes:     norm.Bytes,
		Source:    api.VisualArtifactSourceCapture,
		Caption:   caption,
		Width:     cfgImg.Width,
		Height:    cfgImg.Height,
		Perceive:  true,
		Projected: true,
	}

	outcome.SnapshotCapture = &SnapshotCaptureResult{
		Surface:   "gui",
		Format:    format,
		Width:     cfgImg.Width,
		Height:    cfgImg.Height,
		SizeBytes: int64(len(rawBytes)),
		Caption:   caption,
	}

	return outcome, nil
}
