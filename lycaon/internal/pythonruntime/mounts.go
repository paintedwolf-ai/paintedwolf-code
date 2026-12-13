package pythonruntime

import (
	"context"
	"fmt"
	"path"
	"strings"

	experimentalsys "github.com/tetratelabs/wazero/experimental/sys"
)

var reservedGuestSubtrees = [...]string{
	"/usr/local/lib",
	DefaultGuestPackagesMount,
	"/dev",
	GuestControlBridgeMount,
}

// ReservedGuestSubtrees returns the complete guest subtrees reserved for the
// verified Python runtime image, virtual devices, and host control bridge.
func ReservedGuestSubtrees() []string {
	out := make([]string, len(reservedGuestSubtrees))
	copy(out, reservedGuestSubtrees[:])
	return out
}

// IsReservedGuestPath reports whether guestPath equals or lies beneath a
// reserved guest runtime, device, or control-bridge subtree.
func IsReservedGuestPath(guestPath string) bool {
	cleaned := cleanAbsGuestPath(guestPath)
	if cleaned == "" {
		return false
	}
	for _, prefix := range reservedGuestSubtrees {
		if cleaned == prefix || strings.HasPrefix(cleaned, prefix+"/") {
			return true
		}
	}
	return false
}

func cleanAbsGuestPath(p string) string {
	if p == "" {
		return ""
	}
	cleaned := path.Clean(p)
	if !strings.HasPrefix(cleaned, "/") {
		return ""
	}
	return cleaned
}

func validateInvocationMounts(mounts []MountSpec) error {
	seen := make(map[string]struct{}, len(mounts))
	for _, m := range mounts {
		gp := cleanAbsGuestPath(m.GuestPath)
		if gp == "" {
			return fmt.Errorf("invalid guest mount path %q", m.GuestPath)
		}
		if IsReservedGuestPath(gp) {
			return fmt.Errorf("guest mount path %q collides with reserved runtime subtree", gp)
		}
		if _, dup := seen[gp]; dup {
			return fmt.Errorf("duplicate guest mount path %q", gp)
		}
		seen[gp] = struct{}{}
	}
	return nil
}

type resolvedDocMount struct {
	guestPath string
	fs        *WorkspaceSysFS
}

func resolveInvocationViewGate(useTrustedBootstrap bool, inv Invocation) *ViewGate {
	if inv.ViewGate != nil {
		return inv.ViewGate
	}
	if !useTrustedBootstrap {
		return nil
	}
	return NewViewGate()
}

func buildDocumentSysMounts(
	execCtx context.Context,
	inv Invocation,
	fallbackMount string,
	gate *ViewGate,
	accounting *ExecutionAccounting,
	latch *StopLatch,
	meter *WorkMeter,
) ([]resolvedDocMount, error) {
	if len(inv.Mounts) > 0 {
		if err := validateInvocationMounts(inv.Mounts); err != nil {
			return nil, err
		}
		out := make([]resolvedDocMount, 0, len(inv.Mounts))
		for _, m := range inv.Mounts {
			if m.Adapter == nil {
				return nil, fmt.Errorf("mount %q has nil document adapter", m.GuestPath)
			}
			ns := m.Namespace
			if ns == "" {
				ns = NamespaceWorkspace
			}
			wsFS := NewWorkspaceSysFS(WorkspaceSysFSConfig{
				Context:     execCtx,
				ExecutionID: inv.ExecutionID,
				Namespace:   ns,
				RootID:      m.RootID,
				Branch:      m.Branch,
				Adapter:     m.Adapter,
				Observer:    inv.Observer,
				Latch:       latch,
				Meter:       meter,
				ViewGate:    gate,
				Accounting:  accounting,
			})
			out = append(out, resolvedDocMount{
				guestPath: cleanAbsGuestPath(m.GuestPath),
				fs:        wsFS,
			})
		}
		return out, nil
	}
	if inv.Workspace != nil && fallbackMount != "" {
		wsFS := NewWorkspaceSysFS(WorkspaceSysFSConfig{
			Context:     execCtx,
			ExecutionID: inv.ExecutionID,
			Namespace:   NamespaceWorkspace,
			Adapter:     inv.Workspace,
			Observer:    inv.Observer,
			Latch:       latch,
			Meter:       meter,
			ViewGate:    gate,
			Accounting:  accounting,
		})
		return []resolvedDocMount{{
			guestPath: fallbackMount,
			fs:        wsFS,
		}}, nil
	}
	return nil, nil
}

func resolveBootstrapCWD(fallbackMount, tempGuestPath, rawCWD string) string {
	// Preserve exact bytes (including leading/trailing whitespace in directory
	// names) for absolute host-spelled paths.
	if strings.HasPrefix(rawCWD, "/") {
		return path.Clean(rawCWD)
	}
	if fallbackMount != "" {
		return normalizeGuestCWD(fallbackMount, rawCWD)
	}
	return tempGuestPath
}

func hasSlashMount(docMounts []resolvedDocMount, extra map[string]experimentalsys.FS) bool {
	for _, dm := range docMounts {
		if dm.guestPath == "/" {
			return true
		}
	}
	for k, fsys := range extra {
		if fsys != nil && cleanAbsGuestPath(k) == "/" {
			return true
		}
	}
	return false
}
