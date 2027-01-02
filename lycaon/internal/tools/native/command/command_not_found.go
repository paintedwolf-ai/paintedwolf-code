package command

import (
	"errors"
	"os"
	osexec "os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

func commandNotFoundReject(name string) error {
	name = strings.TrimSpace(name)
	data := map[string]any{}
	if name != "" {
		data["command"] = name
		if near := resolvableNeighbours(name); len(near) > 0 {
			data["resolvable"] = strings.Join(near, ", ")
		}
	}
	return &toolrejection.ToolReject{Code: policycode.CommandNotFound, Data: data}
}

// nameCatalogAlternates states the names the host resource catalog declares for
// the same executable, when any resolve, in place of PATH neighbours.
func nameCatalogAlternates(err error, alternates func(name string) []string) error {
	tr, amended := toolrejection.Amend(err)
	if tr == nil || tr.Code != policycode.CommandNotFound || alternates == nil {
		return err
	}
	name, _ := tr.Data["command"].(string)
	if known := alternates(name); len(known) > 0 {
		tr.Data["resolvable"] = strings.Join(known, ", ")
	}
	return amended
}

// neighbourLimit bounds the reject.
const neighbourLimit = 4

// resolvableNeighbours finds executables on the resolved PATH commands run
// with that are prefixed by the unresolved command.
func resolvableNeighbours(name string) []string {
	if name == "" || strings.ContainsRune(name, os.PathSeparator) {
		return nil
	}
	seen := map[string]struct{}{name: {}}
	var out []string
	for _, dir := range filepath.SplitList(exec.EffectivePathValue()) {
		if dir == "" {
			continue
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			candidate := entry.Name()
			if !strings.HasPrefix(candidate, name) || candidate == name {
				continue
			}
			if _, dup := seen[candidate]; dup {
				continue
			}
			if _, err := exec.LookPathIn(candidate, dir); err != nil {
				continue
			}
			seen[candidate] = struct{}{}
			out = append(out, candidate)
		}
	}
	sort.Strings(out)
	if len(out) > neighbourLimit {
		out = out[:neighbourLimit]
	}
	return out
}

func rejectStartCommandNotFound(err error) error {
	if err == nil {
		return nil
	}
	if confine.IsCommandNotFound(err) {
		var nf *confine.CommandNotFoundError
		if errors.As(err, &nf) && nf != nil {
			return commandNotFoundReject(nf.Name)
		}
		return commandNotFoundReject("")
	}
	var pathErr *osexec.Error
	if errors.As(err, &pathErr) && pathErr != nil && errors.Is(pathErr.Err, osexec.ErrNotFound) {
		return commandNotFoundReject(pathErr.Name)
	}
	if errors.Is(err, osexec.ErrNotFound) {
		return commandNotFoundReject("")
	}
	return nil
}
