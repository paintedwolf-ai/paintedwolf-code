package pythoncatalog

import (
	"fmt"
	"strings"
)

// DiagnoseExtraOrBackend reports an unavailable parser engine, backend, or optional extra
// and names the shipped backend/features when the distribution is installed.
func DiagnoseExtraOrBackend(manifest ImageManifest, distributionName, requestedExtra string) Diagnostic {
	req := strings.TrimSpace(requestedExtra)
	if dist, ok := manifest.FindDistribution(distributionName); ok {
		var avail []string
		if dist.Backend != "" {
			avail = append(avail, dist.Backend)
		}
		for _, f := range dist.Features {
			if f != dist.Backend {
				avail = append(avail, f)
			}
		}
		suggestion := fmt.Sprintf("Use the shipped %s backend.", dist.Backend)
		if dist.NormalizedName == "beautifulsoup4" {
			suggestion = "Use the shipped `html.parser` engine with BeautifulSoup(markup, 'html.parser')."
		}
		return Diagnostic{
			Kind:          DiagnosticUnavailableExtra,
			Requested:     req,
			Message:       fmt.Sprintf("Optional extra or backend %q is unavailable for %s %s in the Portable Python image.", req, dist.Name, dist.Version),
			Available:     avail,
			Suggestion:    suggestion,
			ExternalRoute: ExternalPythonRoute,
		}
	}
	return Diagnostic{
		Kind:          DiagnosticUnavailableExtra,
		Requested:     req,
		Message:       fmt.Sprintf("Optional extra or backend %q is unavailable in the Portable Python image.", req),
		ExternalRoute: ExternalPythonRoute,
	}
}

// DiagnoseCLI reports an unadvertised console script and lists the exposed launch CLIs.
func DiagnoseCLI(manifest ImageManifest, cliName string) Diagnostic {
	names := manifest.AdvertisedConsoleScripts()
	return Diagnostic{
		Kind:          DiagnosticUnknownCLI,
		Requested:     cliName,
		Message:       fmt.Sprintf("Console script %q is not an advertised Portable Python command.", cliName),
		Available:     names,
		Suggestion:    "Use an advertised console script or `python -m <module>`.",
		ExternalRoute: ExternalPythonRoute,
	}
}
