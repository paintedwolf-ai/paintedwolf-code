package native

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	nativefixture "github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
)

func TestMoveLargeAgentSkillsTreeWithinProgramMemoryLimit(t *testing.T) {
	limits, err := toolcontract.CatalogProgramMemoryLimits()
	testutil.FailErr(t, "CatalogProgramMemoryLimits", err)
	mem, err := toolcontract.NewProgramMemory(limits)
	testutil.FailErr(t, "NewProgramMemory", err)

	tmpDir := t.TempDir()
	const fileSize = 256 << 10 // well under MaxRevisionContentBytes (1 MiB)
	fileCount := int(limits.State/fileSize) + 4
	body := bytes.Repeat([]byte("a"), fileSize)
	for i := range fileCount {
		skillPath := filepath.Join(tmpDir, ".agents", "skills", fmt.Sprintf("skill-%03d", i), "SKILL.md")
		testutil.FailErr(t, "mkdir skill", os.MkdirAll(filepath.Dir(skillPath), 0o755))
		testutil.FailErr(t, "write skill", os.WriteFile(skillPath, body, 0o600))
	}

	tc := nativefixture.Context(tmpDir)
	var cards [][]tools.FileChange
	tc.Files.FileChangeReview = func(_ context.Context, changes []tools.FileChange) error {
		cards = append(cards, slices.Clone(changes))
		return nil
	}

	tool := &MoveTool{Boundary: nativefixture.Boundary(t)}
	_, err = tool.Move(t.Context(), MoveInput{
		Memory:      mem,
		Pairs:       []FilePair{{From: ".agents/skills", To: "moved-skills"}},
		Directories: true,
	}, tc)
	testutil.FailErr(t, "move large .agents/skills tree", err)

	if len(cards) != 1 {
		t.Fatalf("asked %d cards, want 1", len(cards))
	}
	if len(cards[0]) < fileCount {
		t.Fatalf("card listed %d changes, want at least %d", len(cards[0]), fileCount)
	}
	seen := 0
	for _, ch := range cards[0] {
		if ch.Preview.AfterBytes == fileSize && ch.Preview.AfterSHA256 != "" {
			seen++
		}
	}
	if seen != fileCount {
		t.Fatalf("card carried size and checksum for %d skill files, want %d", seen, fileCount)
	}
	if _, err := os.Lstat(filepath.Join(tmpDir, "moved-skills", "skill-000", "SKILL.md")); err != nil {
		t.Fatalf("moved skill missing: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(tmpDir, ".agents", "skills")); !os.IsNotExist(err) {
		t.Fatalf("source .agents/skills still exists: %v", err)
	}
}
