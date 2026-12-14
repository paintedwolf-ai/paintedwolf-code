// Command codegen-approval-explanations updates each pack's approval entries.
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/config"

	"github.com/lycaon/lycaon/internal/approvalregistry"
	"github.com/lycaon/lycaon/internal/approvals"
)

func main() {
	check := flag.Bool("check", false, "exit 1 if generated outputs are stale")
	flag.Parse()

	stock, err := approvals.LoadConfigStock()
	if err != nil {
		fatal(err)
	}
	entries, err := approvalregistry.ListEffective()
	if err != nil {
		fatal(err)
	}
	pathByKey := map[string]string{}
	for _, ent := range entries {
		pathByKey[ent.Key] = onDisk(ent.Path.String())
	}

	expected, err := declaredExplanations(stock)
	if err != nil {
		fatal(err)
	}

	if err := approvals.ValidateConfig(expected); err != nil {
		fatal(err)
	}

	if *check {
		return
	}

	platformDir := onDisk(config.PlatformApprovals.String())
	for _, key := range approvals.GateableKeys() {
		path, ok := pathByKey[key]
		if !ok {
			path = filepath.Join(platformDir, key, approvalregistry.ExplainManifestName)
		}
		if err := approvals.WriteExplainYAML(path, key, expected.Explanations[key]); err != nil {
			fatal(err)
		}
	}
	fmt.Println("wrote stock approval explanations")
}

// onDisk maps a bundled source path, which is relative to the embedded config
// filesystem, to its checkout location. Writes run from the Go module dir.
func onDisk(rel string) string {
	if filepath.IsAbs(rel) {
		return rel
	}
	return filepath.Join("config", filepath.FromSlash(rel))
}

// declaredExplanations returns the declared explanation of every gateable key.
// The pack explain.yaml files are the only copy source; a key without a
// complete declaration is refused.
func declaredExplanations(stock *approvals.Config) (*approvals.Config, error) {
	out := &approvals.Config{Explanations: map[string]approvals.ExplanationEntry{}}
	for _, key := range approvals.GateableKeys() {
		entry, ok := stock.Explanations[key]
		if !ok {
			return nil, fmt.Errorf("approval explanation %q is not declared; add %s/%s/%s",
				key, config.PlatformApprovals, key, approvalregistry.ExplainManifestName)
		}
		if entry.Tool != key || strings.TrimSpace(entry.TierHint) == "" {
			return nil, fmt.Errorf("approval explanation %q must declare tool %q and a tier_hint", key, key)
		}
		out.Explanations[key] = entry
	}
	return out, nil
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, err)
	os.Exit(1)
}
