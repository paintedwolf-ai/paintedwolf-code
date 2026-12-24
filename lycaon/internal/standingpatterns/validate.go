package standingpatterns

import (
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/structmatch"
)

// validatePatternCompile accepts a pattern that compiles for at least one of its
// languages.
func validatePatternCompile(ctx context.Context, pattern string, langs []string) error {
	if len(langs) == 0 {
		langs = []string{"go"}
	}
	var err error
	for _, lang := range langs {
		if err = structmatch.ValidatePattern(ctx, lang, pattern); err == nil {
			return nil
		}
	}
	return fmt.Errorf("pattern invalid: %w", err)
}

func langAllowed(lang string, allowed []string) bool {
	if len(allowed) == 0 {
		return true
	}
	lang = strings.ToLower(strings.TrimSpace(lang))
	for _, a := range allowed {
		if a == lang {
			return true
		}
	}
	return false
}
