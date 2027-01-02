package sourceview

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// DirectoryReject reports an attempt to read or mutate a directory where a file is required.
func DirectoryReject(displayPath string) error {
	return &toolrejection.ToolReject{
		Code: policycode.ReadIsDirectory,
		Data: map[string]any{"path": displayPath},
	}
}

func PathNotFound(tool, relPath, fullPath string) error {
	dir := filepath.Dir(fullPath)
	base := filepath.Base(fullPath)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return &toolrejection.ToolReject{
			Code: policycode.ReadPathNotFound,
			Data: map[string]any{"path": relPath, "tool": tool},
		}
	}
	var suggestions []string
	lowerBase := strings.ToLower(base)
	baseStem := strings.TrimSuffix(lowerBase, filepath.Ext(lowerBase))
	for _, e := range entries {
		name := e.Name()
		lower := strings.ToLower(name)
		stem := strings.TrimSuffix(lower, filepath.Ext(lower))
		if strings.Contains(lower, lowerBase) || strings.Contains(lowerBase, lower) ||
			(baseStem != "" && (strings.Contains(stem, baseStem) || strings.Contains(baseStem, stem))) {
			suggestions = append(suggestions, filepath.Join(filepath.Dir(relPath), name))
		}
	}
	if len(suggestions) > 3 {
		suggestions = suggestions[:3]
	}
	data := map[string]any{"path": relPath, "tool": tool}
	if len(suggestions) > 0 {
		data["suggestions"] = suggestions
	}
	return &toolrejection.ToolReject{Code: policycode.ReadPathNotFound, Data: data}
}
