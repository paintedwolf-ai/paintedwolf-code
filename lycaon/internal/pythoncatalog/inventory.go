package pythoncatalog

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// PipResult holds the rendered output and exit status for a read-only pip invocation.
type PipResult struct {
	Stdout     string
	Stderr     string
	ExitStatus int
	Diagnostic *Diagnostic
}

// ExecuteReadOnlyPip formats read-only pip inventory forms bound to manifest.
// Supported forms: list, list --format=json (or --format json), show NAME..., freeze, help.
// Mutation subcommands return a non-zero status and a DiagnosticImageMutation diagnostic.
func ExecuteReadOnlyPip(manifest ImageManifest, args []string, managedRequestHelp bool) (PipResult, error) {
	if err := manifest.Validate(); err != nil {
		return PipResult{}, err
	}
	if len(args) == 0 {
		return PipResult{
			Stderr:     mustHelpText().guidance.Diagnostics.PipUsage.render(nil),
			ExitStatus: 2,
		}, nil
	}
	sub := strings.TrimSpace(args[0])
	rest := args[1:]
	switch sub {
	case InventorySubcommand, "-h", "--help":
		return PipResult{Stdout: RenderPackageHelp(manifest)}, nil
	case "list":
		return executePipList(manifest, rest), nil
	case "show":
		return executePipShow(manifest, rest, managedRequestHelp), nil
	case "freeze":
		return executePipFreeze(manifest, rest), nil
	case "install", "uninstall", "download", "wheel", "upgrade":
		diag := DiagnoseMutation("pip " + sub)
		return PipResult{
			Stderr:     diag.Format() + "\n",
			ExitStatus: 1,
			Diagnostic: &diag,
		}, nil
	default:
		return PipResult{
			Stderr:     mustHelpText().guidance.Diagnostics.PipUnsupported.render(map[string]any{"requested": strconv.Quote(sub)}),
			ExitStatus: 2,
		}, nil
	}
}

func executePipList(manifest ImageManifest, args []string) PipResult {
	format := "columns"
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--format=json":
			format = "json"
		case arg == "--format=columns":
			format = "columns"
		case arg == "--format=freeze":
			format = "freeze"
		case arg == "--format" && i+1 < len(args):
			i++
			format = args[i]
		default:
			return PipResult{
				Stderr:     fmt.Sprintf("pip list: unsupported option %q\n", arg),
				ExitStatus: 2,
			}
		}
	}
	dists := sortedDistributions(manifest.Distributions)
	switch format {
	case "json":
		type item struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		}
		rows := make([]item, 0, len(dists))
		for _, d := range dists {
			rows = append(rows, item{Name: d.Name, Version: d.Version})
		}
		raw, err := json.Marshal(rows)
		if err != nil {
			return PipResult{Stderr: fmt.Sprintf("pip list: encode inventory: %v\n", err), ExitStatus: 1}
		}
		return PipResult{Stdout: string(raw) + "\n", ExitStatus: 0}
	case "freeze":
		return PipResult{Stdout: formatFreezeLines(dists), ExitStatus: 0}
	case "columns":
		nameWidth := len("Package")
		verWidth := len("Version")
		for _, d := range dists {
			if len(d.Name) > nameWidth {
				nameWidth = len(d.Name)
			}
			if len(d.Version) > verWidth {
				verWidth = len(d.Version)
			}
		}
		var b strings.Builder
		fmt.Fprintf(&b, "%-*s %s\n", nameWidth, "Package", "Version")
		fmt.Fprintf(&b, "%s %s\n", strings.Repeat("-", nameWidth), strings.Repeat("-", verWidth))
		for _, d := range dists {
			fmt.Fprintf(&b, "%-*s %s\n", nameWidth, d.Name, d.Version)
		}
		return PipResult{Stdout: b.String(), ExitStatus: 0}
	default:
		return PipResult{
			Stderr:     fmt.Sprintf("pip list: unsupported format %q (supported: columns, json, freeze)\n", format),
			ExitStatus: 2,
		}
	}
}

func executePipShow(manifest ImageManifest, args []string, managedRequestHelp bool) PipResult {
	var names []string
	for _, arg := range args {
		if strings.HasPrefix(arg, "-") {
			return PipResult{
				Stderr:     fmt.Sprintf("pip show: unsupported option %q\n", arg),
				ExitStatus: 2,
			}
		}
		names = append(names, arg)
	}
	if len(names) == 0 {
		return PipResult{
			Stderr:     "ERROR: Please provide a package name or names.\n",
			ExitStatus: 1,
		}
	}
	var out strings.Builder
	var missing []string
	foundCount := 0
	for _, name := range names {
		d, ok := manifest.FindDistribution(name)
		if !ok {
			missing = append(missing, name)
			continue
		}
		if foundCount > 0 {
			out.WriteString("---\n")
		}
		foundCount++
		fmt.Fprintf(&out, "Name: %s\n", d.Name)
		fmt.Fprintf(&out, "Version: %s\n", d.Version)
		fmt.Fprintf(&out, "License: %s\n", d.License)
		fmt.Fprintf(&out, "Location: %s\n", manifest.PackagesRoot)
		fmt.Fprintf(&out, "Imports: %s\n", strings.Join(d.Imports, ", "))
		if d.Backend != "" {
			fmt.Fprintf(&out, "Backend: %s\n", d.Backend)
		}
		if len(d.Features) > 0 {
			fmt.Fprintf(&out, "Features: %s\n", strings.Join(d.Features, ", "))
		}
	}
	if len(missing) > 0 {
		var errOut strings.Builder
		for _, m := range missing {
			fmt.Fprintf(&errOut, "WARNING: Package(s) not found: %s\n", m)
		}
		if foundCount == 0 {
			diag := DiagnoseImport(manifest, missing[0], managedRequestHelp)
			return PipResult{
				Stderr:     errOut.String() + diag.Format() + "\n",
				ExitStatus: 1,
				Diagnostic: &diag,
			}
		}
		return PipResult{Stdout: out.String(), Stderr: errOut.String(), ExitStatus: 0}
	}
	return PipResult{Stdout: out.String(), ExitStatus: 0}
}

func executePipFreeze(manifest ImageManifest, args []string) PipResult {
	if len(args) > 0 {
		return PipResult{
			Stderr:     fmt.Sprintf("pip freeze: unsupported option %q\n", args[0]),
			ExitStatus: 2,
		}
	}
	return PipResult{
		Stdout:     formatFreezeLines(sortedDistributions(manifest.Distributions)),
		ExitStatus: 0,
	}
}

func formatFreezeLines(dists []DistributionRecord) string {
	var b strings.Builder
	for _, d := range dists {
		fmt.Fprintf(&b, "%s==%s\n", d.Name, d.Version)
	}
	return b.String()
}

func sortedDistributions(dists []DistributionRecord) []DistributionRecord {
	out := slices.Clone(dists)
	slices.SortFunc(out, func(a, b DistributionRecord) int {
		return strings.Compare(a.NormalizedName, b.NormalizedName)
	})
	return out
}

// RenderPackageHelp renders the full inventory: every public package, font,
// console script and standard-library capability in manifest.
func RenderPackageHelp(manifest ImageManifest) string {
	fonts := make([]map[string]any, 0, len(manifest.BundledFonts))
	for _, f := range manifest.BundledFonts {
		fonts = append(fonts, map[string]any{"family": f.Family, "style": f.Style, "path": f.GuestPath, "license": f.License})
	}
	packages := make([]map[string]any, 0, len(manifest.Distributions))
	for _, d := range manifest.PublicDistributions() {
		facts := packageFacts(manifest, d)
		facts["backend"] = d.Backend
		if facts["task"] == "" {
			facts["task"] = strings.Join(d.Features, ", ")
		}
		packages = append(packages, facts)
	}
	return mustHelpText().guidance.Pages.Inventory.render(map[string]any{
		"version":        manifest.Interpreter.Version,
		"interpreter":    manifest.Interpreter.Name,
		"target":         manifest.Target,
		"image_id":       manifest.ImageID,
		"packages":       packages,
		"fonts":          fonts,
		"scripts":        manifest.AdvertisedConsoleScripts(),
		"stdlib":         strings.Join(manifest.StdlibCapabilities, ", "),
		"external_route": ExternalPythonRoute,
	})
}

func packageFacts(manifest ImageManifest, d DistributionRecord) map[string]any {
	return map[string]any{
		"name":    d.Name,
		"version": d.Version,
		"imports": strings.Join(d.Imports, ", "),
		"task":    mustHelpText().guidance.taskSummary(manifest, d.NormalizedName),
	}
}

// RenderCompactDiscoverySummary renders the short task index that help prints
// when no query is given. RenderPackageHelp lists everything.
func RenderCompactDiscoverySummary(manifest ImageManifest) string {
	guidance := mustHelpText().guidance
	var highlights []map[string]any
	for _, group := range guidance.Highlights {
		var packages []map[string]any
		for _, name := range group.Distributions {
			if d, ok := manifest.FindDistribution(name); ok && len(d.Imports) > 0 {
				packages = append(packages, map[string]any{"import": d.Imports[0], "task": guidance.taskSummary(manifest, name)})
			}
		}
		if len(packages) > 0 {
			highlights = append(highlights, map[string]any{"title": group.Title, "packages": packages})
		}
	}
	var queries []string
	for _, query := range guidance.ExampleQueries {
		if _, matched := RenderPackageExamples(manifest, query); matched > 0 {
			queries = append(queries, strconv.Quote(query))
		}
	}
	var families []string
	for _, f := range manifest.BundledFonts {
		if !slices.Contains(families, f.Family) {
			families = append(families, f.Family)
		}
	}
	return guidance.Pages.Summary.render(map[string]any{
		"version":           manifest.Interpreter.Version,
		"interpreter":       manifest.Interpreter.Name,
		"target":            manifest.Target,
		"package_count":     len(manifest.PublicDistributions()),
		"highlights":        highlights,
		"font_families":     strings.Join(families, ", "),
		"queries":           strings.Join(queries, ", "),
		"external_route":    ExternalPythonRoute,
		"inventory_command": InventoryCommand,
	})
}

// RenderTargetedHelp renders only the installed distributions and curated examples
// matching query (e.g., "jwt", "repair text", "read .xls", "jproperties", "univers",
// "spdx", "graphql", "css"). When nothing matches the whole query, it renders
// what shares its most telling words and says so. When query is empty, returns RenderCompactDiscoverySummary.
func RenderTargetedHelp(manifest ImageManifest, query string, managedRequestHelp bool) string {
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		return RenderCompactDiscoverySummary(manifest)
	}
	var matchedDists []DistributionRecord
	for _, d := range manifest.PublicDistributions() {
		if distributionMatchesQuery(manifest, d, q) {
			matchedDists = append(matchedDists, d)
		}
	}
	examples, matchedExamples := RenderPackageExamples(manifest, q)
	pages := mustHelpText().guidance.Pages
	var b strings.Builder
	if len(matchedDists) == 0 && matchedExamples == 0 {
		closestDists, closestExamples := closestHelp(manifest, q)
		if len(closestDists) == 0 && len(closestExamples) == 0 {
			return pages.NoMatch.render(map[string]any{"inventory_command": InventoryCommand})
		}
		b.WriteString(pages.Closest.render(map[string]any{"inventory_command": InventoryCommand}))
		matchedDists, matchedExamples = closestDists, len(closestExamples)
		examples = renderExamples(manifest, closestExamples)
	}

	if len(matchedDists) > 0 {
		packages := make([]map[string]any, len(matchedDists))
		for i, d := range matchedDists {
			packages[i] = packageFacts(manifest, d)
		}
		b.WriteString(pages.Packages.render(map[string]any{"packages": packages}))
	}
	if help, ok := guidanceForQuery(matchedDists, q); ok {
		b.WriteString(help.Text)
		if managedRequestHelp {
			b.WriteString(help.ManagedRequestGuidance)
		}
	}
	if matchedExamples > 0 {
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(examples)
	}
	return b.String()
}

// guidanceForQuery returns the declared guidance of the matched distribution
// the query names by distribution or import name.
func guidanceForQuery(matched []DistributionRecord, q string) (distributionHelp, bool) {
	guidance := mustHelpText().guidance.Guidance
	for _, d := range matched {
		help, ok := guidance[d.NormalizedName]
		if ok && (q == d.NormalizedName || slices.Contains(d.Imports, q)) {
			return help, true
		}
	}
	return distributionHelp{}, false
}

func distributionMatchesQuery(manifest ImageManifest, d DistributionRecord, q string) bool {
	if strings.Contains(strings.ToLower(d.Name), q) ||
		strings.Contains(strings.ToLower(d.NormalizedName), q) ||
		strings.Contains(strings.ToLower(mustHelpText().guidance.taskSummary(manifest, d.NormalizedName)), q) {
		return true
	}
	for _, imp := range d.Imports {
		if strings.Contains(strings.ToLower(imp), q) {
			return true
		}
	}
	for _, feat := range d.Features {
		if strings.Contains(strings.ToLower(feat), q) {
			return true
		}
	}
	return false
}
