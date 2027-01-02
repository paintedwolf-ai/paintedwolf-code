package command

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/google/uuid"

	lycexec "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/llm/providerwire"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/internal/visual"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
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

// snapshotCapture is one run whose program draws its own picture: the host
// names the file in the program's environment and attaches what it finds there.
type snapshotCapture struct {
	envVar, path, caption string
	environment           []string
}

func newSnapshotCapture(args map[string]any, scratch string) (snapshotCapture, error) {
	if field := tools.CommandCaptureConflict(args, tools.CommandSnapshotCapture); field != "" {
		return snapshotCapture{}, toolrejection.RejectInvalidArguments(policycode.ToolArgsInvalid, map[string]any{"reason": "snapshot_capture_incompatible", "field": field})
	}
	text := func(config map[string]any, key, fallback string) string {
		if value, _ := config[key].(string); strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
		return fallback
	}
	config, _ := args[tools.CommandSnapshotCapture].(map[string]any)
	shot := snapshotCapture{envVar: text(config, "env_var", "APP_SNAPSHOT"), caption: text(config, "caption", "Native app snapshot")}
	if shot.envVar == snapshotEnvScale || shot.envVar == snapshotEnvView {
		return snapshotCapture{}, toolrejection.RejectInvalidArguments(policycode.ToolArgsInvalid, map[string]any{
			"reason":  "snapshot_capture_reserved_env_var",
			"field":   "snapshot_capture.env_var",
			"env_var": shot.envVar,
		})
	}
	scale := 2.0
	if value, ok := config["scale"].(float64); ok && value > 0 {
		scale = value
	}
	shot.path = filepath.Join(scratch, fmt.Sprintf("snapshot-%s.png", uuid.NewString()))
	variables := map[string]string{shot.envVar: shot.path, snapshotEnvScale: fmt.Sprintf("%.1f", scale)}
	if view := text(config, "view", ""); view != "" {
		variables[snapshotEnvView] = view
	}
	if err := lycexec.ValidateInlineEnv(variables); err != nil {
		return snapshotCapture{}, toolrejection.RejectInvalidArguments(policycode.EnvKeyInvalid, map[string]any{"reason": err.Error()})
	}
	for _, name := range slices.Sorted(maps.Keys(variables)) {
		shot.environment = append(shot.environment, name+"="+variables[name])
	}
	return shot, nil
}

// runSnapshot runs the command like any other and attaches the picture that it
// left at the host's path when it ended with status 0.
func (t *CommandTool) runSnapshot(ctx context.Context, args map[string]any, tctx tools.ToolContext) (string, error) {
	scratch := strings.TrimSpace(tctx.Host.SessionScratchDir)
	if scratch == "" {
		return "", toolrejection.RejectInvalidArguments(policycode.SessionOutputUnavailable, map[string]any{"path": "$scratch"})
	}
	shot, err := newSnapshotCapture(args, scratch)
	if err != nil {
		return "", err
	}
	program := maps.Clone(args)
	delete(program, tools.CommandSnapshotCapture)
	// A call asking for a snapshot never parks; until_complete has no effect beside it.
	delete(program, "until_complete")
	out, err := t.runProgram(ctx, program, tctx, shot.environment)
	if err != nil {
		return out, err
	}
	var ended struct {
		State  api.CommandProgramState `json:"state"`
		Handle string                  `json:"handle"`
		Status int                     `json:"status"`
	}
	if err := json.Unmarshal([]byte(out), &ended); err != nil {
		return "", fmt.Errorf("read snapshot program result: %w", err)
	}
	if ended.State != api.CommandProgramStateCompleted {
		if ended.Handle != "" {
			shot.noteRunning(tctx, ended.Handle)
		} else {
			shot.noteNotCaptured(tctx, ended.State == api.CommandProgramStateInterrupted)
		}
		return out, nil
	}
	if ended.Status != 0 {
		shot.noteNotCaptured(tctx, false)
		return out, nil
	}
	picture, err := shot.attach(tctx)
	if err != nil {
		return out, err
	}
	encoded, err := literaljson.Marshal(picture)
	if err != nil {
		return "", fmt.Errorf("snapshot encode: %w", err)
	}
	return strings.TrimSuffix(out, "}") + `,"snapshot_capture":` + string(encoded) + "}", nil
}

// noteNotCaptured reports that a snapshot run ended or was interrupted without
// producing an attached picture.
func (s snapshotCapture) noteNotCaptured(tctx tools.ToolContext, interrupted bool) {
	if tctx.Effects.Out == nil {
		return
	}
	tctx.Effects.Out.WithLock(func(out *tools.ToolInvocationOut) {
		out.Facts = out.Facts.WithFeedback(policycode.SnapshotNotCaptured, map[string]any{
			"snapshot_not_captured": true, "snapshot_interrupted": interrupted, "env_var": s.envVar, "path": s.path,
		}, nil)
	})
}

// noteRunning says what a snapshot program that has not exited has left at the
// path it was given.
func (s snapshotCapture) noteRunning(tctx tools.ToolContext, handle string) {
	if tctx.Effects.Out == nil {
		return
	}
	info, err := os.Stat(s.path)
	written := err == nil && info.Size() > 0
	tctx.Effects.Out.WithLock(func(out *tools.ToolInvocationOut) {
		out.Facts = out.Facts.WithFeedback(policycode.SnapshotProgramRunning, map[string]any{
			"snapshot_program_running": true, "snapshot_written": written, "env_var": s.envVar, "path": s.path, "live_command_handles": []string{handle},
		}, nil)
	})
}

// attach puts the picture at the host's path on the call's result.
func (s snapshotCapture) attach(tctx tools.ToolContext) (*SnapshotCaptureResult, error) {
	missing := toolrejection.RejectInvalidArguments(policycode.SnapshotFileNotProduced, map[string]any{
		"path": s.path, "env_var": s.envVar, "reason": "snapshot_file_missing_on_zero_exit",
	})
	f, err := projectpaths.OpenForHost(filepath.Dir(s.path), filepath.Base(s.path))
	if err != nil {
		return nil, missing
	}
	defer func() { _ = f.Close() }()
	raw, err := io.ReadAll(io.LimitReader(f, visual.MaxRasterBytes().Int64()))
	if err != nil || len(raw) == 0 {
		return nil, missing
	}
	size, format, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		format = "png"
	}
	norm, err := providerwire.NormalizeImageBytes(raw, "image/"+format, visual.MaxRasterBytes())
	if err != nil {
		return nil, &toolrejection.ToolReject{
			Code: policycode.ImageCorrupted,
			Data: map[string]any{"path": s.path, "format": format, "rejection_reason": err.Error()},
		}
	}
	if out := tctx.Effects.Out; out != nil {
		out.Visual = &tools.VisualCapture{
			Mime: norm.Mime, Bytes: norm.Bytes, Source: api.VisualArtifactSourceCapture, Caption: s.caption,
			Width: size.Width, Height: size.Height, Perceive: true, Projected: true,
		}
	}
	return &SnapshotCaptureResult{
		Surface: "gui", Format: format, Width: size.Width, Height: size.Height, SizeBytes: int64(len(raw)), Caption: s.caption,
	}, nil
}
