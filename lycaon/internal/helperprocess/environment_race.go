//go:build race

package helperprocess

import (
	"os"
	"slices"
	"strings"
)

const (
	raceOptions  = "GORACE="
	raceExitWait = "atexit_sleep_ms="
)

// Environment returns the environment of a helper process that is given env.
//
// The race detector keeps an ending process for a second, to see races of goroutines that outlive
// main. One confined command ends several helpers in turn, so here they end at once; every earlier
// race is still reported. A caller whose GORACE names the wait keeps it, as the packages that test
// the helpers do. A nil env inherits.
func Environment(env []string) []string {
	if env == nil {
		env = os.Environ()
	}
	options := os.Getenv("GORACE")
	given := func(entry string) bool { return strings.HasPrefix(entry, raceOptions) }
	if i := slices.IndexFunc(env, given); i >= 0 {
		options = strings.TrimPrefix(env[i], raceOptions)
	}
	if !strings.Contains(options, raceExitWait) {
		options += " " + raceExitWait + "0"
	}
	return append(slices.DeleteFunc(slices.Clone(env), given), raceOptions+options)
}
