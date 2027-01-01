package native

import (
	"context"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/syntaxhealth"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/sourceview"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// checkTaken checks the files that a command is about to remove or to write
// over. A folder stands for the files in it that the session knows.
func checkTaken(ctx context.Context, tctx tools.ToolContext, memory *toolcontract.ProgramMemory, removes bool, target mutationTarget) ([]sourceview.UnseenChange, error) {
	info, err := os.Lstat(target.Abs)
	if err != nil || tctx.Source.History.Reads == nil {
		return nil, nil
	}
	targets := []mutationTarget{target}
	if info.IsDir() {
		targets = nil
		for _, abs := range sourceview.KnownFilesUnder(ctx, tctx, target.Abs) {
			rel, err := filepath.Rel(target.Abs, abs)
			if err != nil {
				return nil, err
			}
			targets = append(targets, mutationTarget{Abs: abs, Location: fseffect.Location{Root: target.Location.Root, Rel: filepath.Join(target.Location.Rel, rel)}})
		}
	}
	var files []sourceview.Replaced
	for _, target := range targets {
		info, err := os.Lstat(target.Abs)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		held, err := captureAgentFileAt(target.Location, ctx, memory, true)
		if held.release != nil {
			defer held.release()
		}
		if err != nil {
			return nil, err
		}
		if held.exists {
			files = append(files, sourceview.Replaced{Abs: target.Abs, Removes: removes, SHA256: held.sha256, Content: held.content})
		}
	}
	return sourceview.CheckReplaced(ctx, tctx, files...)
}

// captureReplacement records the text that a copy or a move put in the place of
// another. A file that stood there alone is no edit.
func captureReplacement(ctx context.Context, tctx tools.ToolContext, resolved projectpaths.Resolved, before syntaxhealth.Before, memory *toolcontract.ProgramMemory) {
	if !before.Exists || before.Unknown {
		return
	}
	now := textBeforeMove(ctx, resolvedMutationTarget(resolved), memory)
	if now.Exists && !now.Unknown {
		captureFileEdit(tctx, resolved, textEdit{before: &before.Text, after: now.Text})
	}
}
