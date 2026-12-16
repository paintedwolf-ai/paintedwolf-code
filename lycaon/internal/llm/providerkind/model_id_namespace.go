package providerkind

import (
	"fmt"
	"slices"
	"strings"
)

type profileSegment uint8

const (
	profileRegion profileSegment = iota + 1
	profileVendor
)

type profileForms map[string]profileSegment

func (c *Catalog) registerProfile(k Kind) error {
	if k.ModelIDNamespace != ModelIDNamespaceBedrockProfile {
		if len(k.ProfileResolutionPrefixes)+len(k.ProfileVendorPrefixes) != 0 {
			return fmt.Errorf("profile prefixes require the bedrock_profile namespace")
		}
		return nil
	}
	if c.profile != nil {
		return fmt.Errorf("multiple declarations for the bedrock_profile namespace")
	}
	if len(k.ProfileVendorPrefixes) == 0 || len(k.RateIDPrefixes) == 0 {
		return fmt.Errorf("bedrock_profile requires vendor and rate prefixes")
	}
	forms := profileForms{}
	for _, source := range []struct {
		segment  profileSegment
		prefixes []string
	}{
		{profileRegion, slices.Concat(k.RateIDPrefixes, k.ProfileResolutionPrefixes)},
		{profileVendor, k.ProfileVendorPrefixes},
	} {
		for _, prefix := range source.prefixes {
			key, ok := strings.CutSuffix(prefix, ".")
			if !ok || key == "" || strings.ContainsAny(key, "./ \t\r\n") || strings.ToLower(key) != key {
				return fmt.Errorf("invalid profile prefix %q", prefix)
			}
			if _, exists := forms[key]; exists {
				return fmt.Errorf("duplicate profile prefix %q", prefix)
			}
			forms[key] = source.segment
		}
	}
	c.profile = forms
	return nil
}

func (forms profileForms) strip(id string) []string {
	var out []string
	for _, segment := range []profileSegment{profileRegion, profileVendor} {
		key, model, ok := strings.Cut(id, ".")
		if ok && model != "" && forms[key] == segment {
			out = append(out, model)
			id = model
		}
	}
	return out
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
		catalog, err := Load()
		if err != nil {
			return nil
		}
		return catalog.profile.strip(id)
	default:
		return nil
	}
}
