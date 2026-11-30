package portablepythonconfig

import _ "embed"

//go:embed bundled-manifest.yaml
var bundledManifestYAML string

// BundledManifestYAML returns a copy of the embedded native engine manifest.
func BundledManifestYAML() []byte { return []byte(bundledManifestYAML) }
