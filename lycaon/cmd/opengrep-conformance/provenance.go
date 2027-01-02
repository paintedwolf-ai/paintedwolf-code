package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/url"
	"strings"
)

type projectProvenance struct {
	Origin        string            `yaml:"origin"`
	Revision      string            `yaml:"revision"`
	License       string            `yaml:"license"`
	SamplingUnit  string            `yaml:"sampling_unit"`
	Adjudicator   string            `yaml:"adjudicator"`
	UsedForTuning *bool             `yaml:"used_for_tuning"`
	SourceSHA256  map[string]string `yaml:"source_sha256"`
}

func validateHeldOutProject(project projectCase, units map[string]bool, sources map[[2]string]bool) error {
	p := project.Provenance
	if p == nil || p.UsedForTuning == nil || *p.UsedForTuning || strings.TrimSpace(p.License) == "" || strings.TrimSpace(p.Adjudicator) == "" || p.SamplingUnit == "" || units[p.SamplingUnit] || project.Framework == "" || len(project.Families) == 0 {
		return fmt.Errorf("%s: held-out evidence needs untuned provenance, a distinct sampling unit, license, adjudicator, framework, and families", project.Name)
	}
	if err := validateProjectProvenance(project); err != nil {
		return err
	}
	canonicalOrigin, err := canonicalOriginURL(p.Origin)
	if err != nil {
		return fmt.Errorf("%s: %w", project.Name, err)
	}
	sourceKey := [2]string{
		canonicalOrigin,
		strings.ToLower(strings.TrimSpace(p.Revision)),
	}
	if sources[sourceKey] {
		return fmt.Errorf("%s: duplicate held-out project origin and revision (%s @ %s)", project.Name, p.Origin, p.Revision)
	}
	units[p.SamplingUnit] = true
	sources[sourceKey] = true
	return nil
}

func canonicalOriginURL(raw string) (string, error) {
	origin, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || origin.Scheme != "https" || origin.Host == "" || origin.User != nil {
		return "", fmt.Errorf("provenance origin must be an HTTPS source URL")
	}
	origin.Scheme = strings.ToLower(origin.Scheme)
	origin.Host = strings.ToLower(origin.Host)
	return strings.TrimRight(origin.String(), "/"), nil
}

func validateProjectProvenance(project projectCase) error {
	p := project.Provenance
	if _, err := canonicalOriginURL(p.Origin); err != nil {
		return fmt.Errorf("%s: %w", project.Name, err)
	}
	if _, err := hex.DecodeString(p.Revision); err != nil || (len(p.Revision) != 40 && len(p.Revision) != 64) {
		return fmt.Errorf("%s: provenance requires an immutable source revision", project.Name)
	}
	if len(p.SourceSHA256) != len(project.Files) {
		return fmt.Errorf("%s: provenance must bind every source file", project.Name)
	}
	for path, source := range project.Files {
		if p.SourceSHA256[path] != fmt.Sprintf("%x", sha256.Sum256([]byte(source))) {
			return fmt.Errorf("%s: source differs from its reviewed provenance: %s", project.Name, path)
		}
	}
	return nil
}
