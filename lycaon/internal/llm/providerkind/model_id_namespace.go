package providerkind

import "strings"

var bedrockGeoPrefixes = []string{
	"us-gov.", "apac.", "global.", "us.", "eu.", "ap.", "jp.", "au.", "ca.", "sa.", "me.", "af.",
}

var bedrockVendorPrefixes = []string{
	"anthropic.", "amazon.", "meta.", "mistral.", "deepseek.", "openai.", "qwen.",
	"cohere.", "ai21.", "stability.", "writer.", "luma.", "twelvelabs.", "google.",
	"moonshot.", "zai.", "minimax.", "nvidia.",
}

// StripModelID returns the normalized model ID forms produced by stripping ns
// from modelID, in order from most-specific to bare ID. Parsing is strictly
// keyed by the declared ModelIDNamespace value; malformed inputs and
// ModelIDNamespaceNone return nil.
func (ns ModelIDNamespace) StripModelID(modelID string) []string {
	id := strings.ToLower(strings.TrimSpace(modelID))
	if id == "" {
		return nil
	}
	switch ns {
	case ModelIDNamespaceFireworksAccount:
		rest, ok := strings.CutPrefix(id, "accounts/")
		if !ok {
			return nil
		}
		for _, segment := range []string{"/models/", "/routers/"} {
			account, model, found := strings.Cut(rest, segment)
			if found && account != "" && !strings.Contains(account, "/") && model != "" {
				return []string{model}
			}
		}
		return nil
	case ModelIDNamespaceCloudflareScoped:
		var rest string
		var ok bool
		if rest, ok = strings.CutPrefix(id, "@cf/"); !ok {
			rest, ok = strings.CutPrefix(id, "@hf/")
		}
		if !ok {
			return nil
		}
		vendor, model, ok := strings.Cut(rest, "/")
		if !ok || vendor == "" || model == "" {
			return nil
		}
		return []string{model}
	case ModelIDNamespaceVendorSlash:
		vendor, model, ok := strings.Cut(id, "/")
		if !ok || vendor == "" || model == "" || strings.HasPrefix(vendor, "@") || strings.Contains(model, "/") {
			return nil
		}
		return []string{model}
	case ModelIDNamespaceBedrockProfile:
		var out []string
		cur := id
		for _, geo := range bedrockGeoPrefixes {
			if after, ok := strings.CutPrefix(cur, geo); ok && after != "" {
				out = append(out, after)
				cur = after
				break
			}
		}
		for _, vendor := range bedrockVendorPrefixes {
			if after, ok := strings.CutPrefix(cur, vendor); ok && after != "" {
				out = append(out, after)
				break
			}
		}
		return out
	default:
		return nil
	}
}
