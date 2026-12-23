package providerkind

import (
	"fmt"
	"slices"
	"strings"
)

// ModelIDNamespace keeps profile rules with the catalog that selected them.
type ModelIDNamespace struct {
	name             string
	regions, vendors string
}

const bedrockProfile = "bedrock_profile"

var (
	ModelIDNamespaceNone             = ModelIDNamespace{}
	ModelIDNamespaceFireworksAccount = ModelIDNamespace{name: "fireworks_account"}
	ModelIDNamespaceCloudflareScoped = ModelIDNamespace{name: "cloudflare_scoped"}
	ModelIDNamespaceVendorSlash      = ModelIDNamespace{name: "vendor_slash"}
)

func (ns ModelIDNamespace) String() string { return ns.name }

func (ns ModelIDNamespace) MarshalText() ([]byte, error) { return []byte(ns.name), nil }

func (ns *ModelIDNamespace) UnmarshalText(text []byte) error {
	// Parse binds the declared prefixes after decoding the complete kind.
	*ns = ModelIDNamespace{name: string(text)}
	return nil
}

func (ns ModelIDNamespace) IsBedrockProfile() bool { return ns.name == bedrockProfile }

func parseNamespaceName(raw string) (ModelIDNamespace, bool) {
	name := strings.ToLower(strings.TrimSpace(raw))
	if name == "" || name == "none" {
		return ModelIDNamespaceNone, true
	}
	if _, ok := namespaceForms[name]; ok {
		return ModelIDNamespace{name: name}, true
	}
	return ModelIDNamespaceNone, false
}

// ParseModelIDNamespace binds explicit provider overrides to the active catalog.
func ParseModelIDNamespace(raw string) (ModelIDNamespace, bool) {
	ns, ok := parseNamespaceName(raw)
	if !ok || !ns.IsBedrockProfile() {
		return ns, ok
	}
	catalog, err := Load()
	if err != nil || !catalog.profileNamespace.IsBedrockProfile() {
		return ModelIDNamespaceNone, false
	}
	return catalog.profileNamespace, true
}

// Canonical segment boundaries make equality independent of declaration order.
func profileDictionary(prefixes []string) string {
	slices.Sort(prefixes)
	return "." + strings.Join(prefixes, "")
}

func (c *Catalog) registerProfile(k *Kind) error {
	if !k.ModelIDNamespace.IsBedrockProfile() {
		if len(k.ProfileResolutionPrefixes)+len(k.ProfileVendorPrefixes) != 0 {
			return fmt.Errorf("profile prefixes require the bedrock_profile namespace")
		}
		return nil
	}
	if c.profileNamespace.IsBedrockProfile() {
		return fmt.Errorf("multiple declarations for the bedrock_profile namespace")
	}
	if len(k.ProfileVendorPrefixes) == 0 || len(k.RateIDPrefixes) == 0 {
		return fmt.Errorf("bedrock_profile requires vendor and rate prefixes")
	}
	regions := slices.Concat(k.RateIDPrefixes, k.ProfileResolutionPrefixes)
	seen := make(map[string]struct{})
	for _, prefix := range slices.Concat(regions, k.ProfileVendorPrefixes) {
		key, ok := strings.CutSuffix(prefix, ".")
		if !ok || key == "" || strings.ContainsAny(key, "./ \t\r\n") || strings.ToLower(key) != key {
			return fmt.Errorf("invalid profile prefix %q", prefix)
		}
		if _, exists := seen[key]; exists {
			return fmt.Errorf("duplicate profile prefix %q", prefix)
		}
		seen[key] = struct{}{}
	}
	k.ModelIDNamespace.regions = profileDictionary(regions)
	k.ModelIDNamespace.vendors = profileDictionary(slices.Clone(k.ProfileVendorPrefixes))
	c.profileNamespace = k.ModelIDNamespace
	return nil
}

func (ns ModelIDNamespace) stripProfile(id string) []string {
	var out []string
	for _, dictionary := range []string{ns.regions, ns.vendors} {
		key, model, ok := strings.Cut(id, ".")
		if ok && model != "" && key != "" && strings.Contains(dictionary, "."+key+".") {
			out = append(out, model)
			id = model
		}
	}
	return out
}

// namespaceForms is the one table of namespace names and their strip forms;
// parsing and stripping both read it.
var namespaceForms = map[string]func(ModelIDNamespace, string) []string{
	ModelIDNamespaceFireworksAccount.name: stripFireworksAccount,
	ModelIDNamespaceCloudflareScoped.name: stripCloudflareScoped,
	ModelIDNamespaceVendorSlash.name:      stripVendorSlash,
	bedrockProfile:                        ModelIDNamespace.stripProfile,
}

// StripModelID returns the normalized model ID forms produced by stripping ns
// from modelID, in order from most-specific to bare ID. Parsing is strictly
// keyed by the declared ModelIDNamespace value; malformed inputs and
// ModelIDNamespaceNone return nil.
func (ns ModelIDNamespace) StripModelID(modelID string) []string {
	id := strings.ToLower(strings.TrimSpace(modelID))
	strip, ok := namespaceForms[ns.name]
	if id == "" || !ok {
		return nil
	}
	return strip(ns, id)
}

func stripFireworksAccount(_ ModelIDNamespace, id string) []string {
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
}

func stripCloudflareScoped(_ ModelIDNamespace, id string) []string {
	rest, ok := strings.CutPrefix(id, "@cf/")
	if !ok {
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
}

func stripVendorSlash(_ ModelIDNamespace, id string) []string {
	vendor, model, ok := strings.Cut(id, "/")
	if !ok || vendor == "" || model == "" || strings.HasPrefix(vendor, "@") || strings.Contains(model, "/") {
		return nil
	}
	return []string{model}
}
