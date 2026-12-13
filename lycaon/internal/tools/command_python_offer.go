package tools

import (
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/toolcontract"
)

// ProjectCommandPythonMeta appends bundled-Python secret-resolution guidance
// and the manifest-backed public import inventory once onto clean canonical
// command metadata strictly from the request's resolved Reader view.
// Never mutates the caller's DescriptionParts backing array.
func ProjectCommandPythonMeta(meta ToolMeta, offer toolcontract.CommandPythonOfferView) ToolMeta {
	if !offer.BundledAvailable {
		return meta
	}
	parts := slices.Clone(meta.DescriptionParts)
	if offer.ResolvesSecrets && !slices.Contains(parts, "python_resolves_secrets") {
		if clause := strings.TrimSpace(meta.DescriptionEffects["python_resolves_secrets"]); clause != "" {
			meta.Description = strings.TrimSpace(meta.Description + " " + clause)
			parts = append(parts, "python_resolves_secrets")
		}
	}
	if offer.PublicImports != nil && !slices.Contains(parts, "bundled_python_public_imports") {
		inv := "Bundled Python imports: (none)."
		if len(offer.PublicImports) > 0 {
			inv = "Bundled Python imports: " + strings.Join(offer.PublicImports, ", ") + "."
		}
		meta.Description = strings.TrimSpace(meta.Description + " " + inv)
		parts = append(parts, "bundled_python_public_imports")
	}
	meta.DescriptionParts = parts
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
