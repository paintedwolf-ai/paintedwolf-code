// Package ecosystem names the package ecosystems that manifests, advisories
// and scanners refer to.
package ecosystem

import "strings"

const (
	Go       = "go"
	NPM      = "npm"
	PyPI     = "pypi"
	Crates   = "crates.io"
	RubyGems = "rubygems"
	Maven    = "maven"
	NuGet    = "nuget"
	Scarb    = "scarbs.xyz"
)

// Normalize maps a package manager's or scanner's label to its ecosystem. A
// label it does not know is returned in lower case.
func Normalize(label string) string {
	label = strings.ToLower(strings.TrimSpace(label))
	switch label {
	case "golang", "gomod", "go-module":
		return Go
	case "node", "nodejs", "yarn", "pnpm":
		return NPM
	case "pip", "pipenv", "poetry", "python":
		return PyPI
	case "cargo", "crate", "rust":
		return Crates
	case "bundler", "gem", "ruby":
		return RubyGems
	case "gradle", "java":
		return Maven
	case "dotnet":
		return NuGet
	default:
		return label
	}
}
