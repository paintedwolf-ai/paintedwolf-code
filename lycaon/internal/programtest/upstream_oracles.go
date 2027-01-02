package programtest

import (
	"embed"
	"encoding/json"
)

//go:embed testdata/reference-runs
var referenceRuns embed.FS

// UpstreamOracleCase is one run of a pinned upstream program and its answer.
type UpstreamOracleCase struct {
	ID      string   `json:"id"`
	Command string   `json:"command"`
	Argv    []string `json:"argv"`
	// Tags names the reference tags file that the run finds as its default.
	Tags     string `json:"tags,omitempty"`
	StdinHex string `json:"stdin_hex"`
	// PtyKeysHex holds the keys typed in a run that has a terminal.
	PtyKeysHex string `json:"pty_keys_hex,omitempty"`
	// StdoutHex is all of the output, or its start when StdoutFullLen is set.
	StdoutHex     string `json:"stdout_hex"`
	StdoutFullLen int    `json:"stdout_full_len,omitempty"`
	StdoutSHA256  string `json:"stdout_sha256"`
	Stderr        string `json:"stderr"`
	Status        int    `json:"status"`
}

// Interactive reports a run whose answer needs a terminal.
func (c UpstreamOracleCase) Interactive() bool { return c.PtyKeysHex != "" }

// UpstreamOracleSuite holds every recorded run and its environment.
type UpstreamOracleSuite struct {
	ReplayEnv map[string]string    `json:"replay_env"`
	Oracles   []UpstreamOracleCase `json:"oracles"`
}

// CommandHelp is the OwnHelp of a command as a whole.
const CommandHelp = "command"

// AcceptedDifferences gives one reason for the runs that answer differently
// here, and what they answer instead.
type AcceptedDifferences struct {
	Reason string                        `json:"reason"`
	Runs   map[string]AcceptedDifference `json:"runs"`
}

// AcceptedDifference replaces the parts of a reference answer that it sets.
type AcceptedDifference struct {
	Status *int    `json:"status,omitempty"`
	Stdout *string `json:"stdout,omitempty"`
	Stderr *string `json:"stderr,omitempty"`
	// OwnHelp means the output is our catalog's help: CommandHelp, or that on a
	// kind of expression.
	OwnHelp string `json:"own_help,omitempty"`
	// Refusal is the code of a run that does not start.
	Refusal string `json:"refusal,omitempty"`
}

func LoadUpstreamOracles() (UpstreamOracleSuite, error) {
	return loadReferenceJSON[UpstreamOracleSuite]("runs.json")
}

func LoadAcceptedDifferences() ([]AcceptedDifferences, error) {
	return loadReferenceJSON[[]AcceptedDifferences]("accepted-differences.json")
}

func loadReferenceJSON[T any](name string) (value T, err error) {
	raw, err := referenceRuns.ReadFile("testdata/reference-runs/" + name)
	if err != nil {
		return value, err
	}
	err = json.Unmarshal(raw, &value)
	return value, err
}

// LoadReferenceTags reads every tags file of the recorded runs by its name.
func LoadReferenceTags() (map[string][]byte, error) {
	const dir = "testdata/reference-runs/tags"
	entries, err := referenceRuns.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	files := make(map[string][]byte, len(entries))
	for _, entry := range entries {
		if files[entry.Name()], err = referenceRuns.ReadFile(dir + "/" + entry.Name()); err != nil {
			return nil, err
		}
	}
	return files, nil
}
