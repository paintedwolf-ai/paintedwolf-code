package native

import (
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools/native/nativeutility"
	"github.com/lycaon/lycaon/internal/tools/native/sourceview"
	"github.com/lycaon/lycaon/internal/tools/native/toolkit"
)

var allowedChmodPerm = map[uint32]struct{}{
	0o755: {},
	0o750: {},
	0o744: {},
	0o700: {},
	0o644: {},
	0o640: {},
	0o600: {},
	0o664: {},
}

func resolveChmodMode(current os.FileMode, spec string) (os.FileMode, error) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return 0, toolkit.MissingArg("mode")
	}
	if strings.ContainsAny(spec, "sStT") {
		return 0, &toolrejection.ToolReject{
			Code: policycode.ChmodSpecialBitDenied,
			Data: map[string]any{"mode": spec},
		}
	}
	if isOctalModeSpec(spec) {
		return parseOctalChmodMode(spec)
	}
	return applySymbolicChmodMode(current, spec)
}

func isOctalModeSpec(spec string) bool {
	if spec == "" {
		return false
	}
	for _, r := range spec {
		if r < '0' || r > '7' {
			return false
		}
	}
	return len(spec) == 3 || len(spec) == 4
}

func parseOctalChmodMode(spec string) (os.FileMode, error) {
	if !isOctalModeSpec(spec) {
		return 0, chmodModeDenied(spec)
	}
	if len(spec) == 4 {
		var special uint32
		if _, err := fmt.Sscanf(spec, "%o", &special); err != nil {
			return 0, chmodModeDenied(spec)
		}
		if special&0o7000 != 0 {
			return 0, &toolrejection.ToolReject{
				Code: policycode.ChmodSpecialBitDenied,
				Data: map[string]any{"mode": spec},
			}
		}
	}
	key := spec
	if len(key) > 3 {
		key = key[len(key)-3:]
	}
	var perm uint32
	if _, err := fmt.Sscanf(key, "%o", &perm); err != nil {
		return 0, chmodModeDenied(spec)
	}
	mode := os.FileMode(perm & 0o777)
	if err := validateChmodResult(mode); err != nil {
		return 0, err
	}
	return mode, nil
}

func applySymbolicChmodMode(current os.FileMode, spec string) (os.FileMode, error) {
	changed, ok := nativeutility.SymbolicMode(spec, uint32(current.Perm()), current.IsDir())
	if !ok {
		return 0, chmodModeDenied(spec)
	}
	mode := os.FileMode(changed)
	if err := validateChmodResult(mode); err != nil {
		return 0, err
	}
	return mode, nil
}

func validateChmodResult(mode os.FileMode) error {
	perm := uint32(mode & 0o777)
	if perm == 0o777 || perm == 0o666 {
		return chmodModeDenied(sourceview.FormatFileMode(perm))
	}
	if _, ok := allowedChmodPerm[perm]; !ok {
		return chmodModeDenied(sourceview.FormatFileMode(perm))
	}
	return nil
}

func chmodModeDenied(mode string) error {
	return &toolrejection.ToolReject{
		Code: policycode.ChmodModeDenied,
		Data: map[string]any{"mode": mode, "chmod_allowed_modes": allowedChmodModes()},
	}
}

func allowedChmodModes() []string {
	modes := make([]string, 0, len(allowedChmodPerm))
	for mode := range allowedChmodPerm {
		modes = append(modes, sourceview.FormatFileMode(mode))
	}
	sort.Strings(modes)
	return modes
}
