package layeredfs

import (
	"errors"
	"syscall"
)

// LowerXattrs confines each component to the selected backing root and never follows a final link.
func LowerXattrs(root, rel string) (map[string][]byte, error) {
	clean, err := SanitizeRelPath(rel)
	if err != nil {
		return nil, err
	}
	provider, err := newOSLowerProvider(root, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = provider.close() }()
	return provider.ListXattr(clean)
}

func lowerAttributes(c *Core, provider LowerProvider, path QualifiedPath) (map[string][]byte, error) {
	if hooks := c.cfg.FaultHooks; hooks != nil && hooks.LowerXattrHook != nil {
		if err := hooks.LowerXattrHook(path); err != nil {
			if errors.Is(err, syscall.ENOTSUP) {
				return nil, nil
			}
			return nil, err
		}
	}
	return provider.ListXattr(path.Rel)
}
