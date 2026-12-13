package tools

import (
	"strings"

	"github.com/lycaon/lycaon/internal/toolcontract"
)

// ProjectCommandPythonMeta appends bundled-Python secret-resolution guidance
// and the manifest-backed public import inventory once to the offered command
// description strictly from the request's resolved Reader view.
func ProjectCommandPythonMeta(meta ToolMeta, offer toolcontract.CommandPythonOfferView) ToolMeta {
	meta = stripCommandPythonMeta(meta)
	if !offer.BundledAvailable {
		return meta
	}
	if offer.ResolvesSecrets {
		if clause := strings.TrimSpace(meta.DescriptionEffects["python_resolves_secrets"]); clause != "" {
			meta.Description = strings.TrimSpace(meta.Description + " " + clause)
			meta.DescriptionParts = append(meta.DescriptionParts, "python_resolves_secrets")
		}
	}
	if offer.PublicImports != nil {
		inv := "Bundled Python imports: (none)."
		if len(offer.PublicImports) > 0 {
			inv = "Bundled Python imports: " + strings.Join(offer.PublicImports, ", ") + "."
		}
		meta.Description = strings.TrimSpace(meta.Description + " " + inv)
		meta.DescriptionParts = append(meta.DescriptionParts, "bundled_python_public_imports")
	}
	return meta
}

// ApplyCommandPythonOffer projects the command tool description in metas from
// the request's resolved Reader view, returning a new slice without mutating
// the caller's slice.
func ApplyCommandPythonOffer(metas []ToolMeta, offer toolcontract.CommandPythonOfferView) []ToolMeta {
	if len(metas) == 0 {
		return metas
	}
	out := append([]ToolMeta(nil), metas...)
	for i := range out {
		if out[i].Name == "command" {
			out[i] = ProjectCommandPythonMeta(out[i], offer)
		}
	}
	return out
}

func stripCommandPythonMeta(meta ToolMeta) ToolMeta {
	if len(meta.DescriptionParts) == 0 {
		return meta
	}
	filtered := make([]string, 0, len(meta.DescriptionParts))
	removed := false
	for _, part := range meta.DescriptionParts {
		if part == "python_resolves_secrets" || part == "bundled_python_public_imports" {
			removed = true
			continue
		}
		filtered = append(filtered, part)
	}
	if !removed {
		return meta
	}
	if idx := strings.Index(meta.Description, " Bundled Python imports:"); idx >= 0 {
		meta.Description = strings.TrimSpace(meta.Description[:idx])
	}
	if clause := strings.TrimSpace(meta.DescriptionEffects["python_resolves_secrets"]); clause != "" {
		meta.Description = strings.TrimSpace(strings.TrimSuffix(meta.Description, clause))
	}
	meta.DescriptionParts = filtered
	return meta
}
