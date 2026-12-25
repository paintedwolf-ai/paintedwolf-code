package confine

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/config"
)

// harmlessRefusals maps an operation to the targets whose refusal a program ignores.
type harmlessRefusals map[string][]*regexp.Regexp

func (h harmlessRefusals) covers(operation, target string) bool {
	for _, pattern := range h[operation] {
		if pattern.MatchString(target) {
			return true
		}
	}
	return false
}

var bundledHarmlessRefusals = sync.OnceValues(func() (harmlessRefusals, error) {
	raw, err := config.Read(config.HarmlessRefusals)
	if err != nil {
		return nil, fmt.Errorf("harmless refusals: %w", err)
	}
	return parseHarmlessRefusals(raw)
})

// CheckHarmlessRefusals reports whether the bundled catalog can be used.
func CheckHarmlessRefusals() error {
	_, err := bundledHarmlessRefusals()
	return err
}

func isHarmlessRefusal(operation, target string) bool {
	catalog, err := bundledHarmlessRefusals()
	return err == nil && catalog.covers(operation, target)
}

func parseHarmlessRefusals(raw []byte) (harmlessRefusals, error) {
	var file struct {
		Version  int `yaml:"version"`
		Refusals []struct {
			Reason    string   `yaml:"reason"`
			Operation string   `yaml:"operation"`
			Targets   []string `yaml:"targets"`
		} `yaml:"refusals"`
	}
	if err := config.DecodeYAML(raw, &file); err != nil {
		return nil, fmt.Errorf("harmless refusals: %w", err)
	}
	if file.Version != 1 {
		return nil, fmt.Errorf("harmless refusals: version %d is not supported", file.Version)
	}
	catalog := harmlessRefusals{}
	for _, entry := range file.Refusals {
		if strings.TrimSpace(entry.Reason) == "" || entry.Operation == "" || len(entry.Targets) == 0 {
			return nil, errors.New("harmless refusals: an entry needs a reason, an operation and targets")
		}
		for _, target := range entry.Targets {
			pattern, err := harmlessTarget(target)
			if err != nil {
				return nil, err
			}
			catalog[entry.Operation] = append(catalog[entry.Operation], pattern)
		}
	}
	return catalog, nil
}

func harmlessTarget(target string) (*regexp.Regexp, error) {
	rest, anywhere := strings.CutPrefix(target, "**/")
	if rest == "" || !anywhere && !strings.HasPrefix(rest, "/") || strings.Contains(rest, "**") {
		return nil, fmt.Errorf("harmless refusals: target %q is neither a full path nor a name in any folder", target)
	}
	quoted := strings.NewReplacer(`\*`, `[^/]+`, `<number>`, `[0-9]+`).Replace(regexp.QuoteMeta(rest))
	if anywhere {
		quoted = `(?:.*/)?` + quoted
	}
	return regexp.Compile(`(?s)\A` + quoted + `\z`)
}
