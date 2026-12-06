package gitexec

import (
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/exec"
)

// Signing authority comes from invocation fields and installed programs.
type signingSubject string

const (
	signingSubjectCommit signingSubject = "commits"
	signingSubjectTag    signingSubject = "tags"
)

// signingCommands maps commands to signed object types.
var signingCommands = map[string]signingSubject{
	"commit":      signingSubjectCommit,
	"commit-tree": signingSubjectCommit,
	"merge":       signingSubjectCommit,
	"rebase":      signingSubjectCommit,
	"cherry-pick": signingSubjectCommit,
	"revert":      signingSubjectCommit,
	"am":          signingSubjectCommit,
	"tag":         signingSubjectTag,
}

// Short signing flags have command-specific meanings.
var signingFlags = map[signingSubject]signRequestFlags{
	signingSubjectCommit: {
		exact:  []string{"-S", "--gpg-sign"},
		prefix: []string{"-S", "--gpg-sign="},
		off:    []string{"--no-gpg-sign"},
	},
	signingSubjectTag: {
		exact:  []string{"-s", "--sign", "-u"},
		prefix: []string{"-u", "--local-user="},
		off:    []string{"--no-sign"},
	},
}

// signingConfigKeys maps object types to their opt-in setting.
var signingConfigKeys = map[signingSubject]string{
	signingSubjectCommit: "commit.gpgsign",
	signingSubjectTag:    "tag.gpgsign",
}

type signRequestFlags struct {
	exact  []string
	prefix []string
	off    []string
}

// These global options consume the following token.
var gitGlobalOptionsWithValue = map[string]bool{
	"-c":           true,
	"-C":           true,
	"--exec-path":  true,
	"--git-dir":    true,
	"--work-tree":  true,
	"--namespace":  true,
	"--config-env": true,
}

func signingUnsupported(args []string, opts Opts) *SigningUnsupportedError {
	subject, ok := signingRequested(args, opts.ExtraConfig)
	if !ok && opts.HostSign {
		subject, ok = signingSubjectCommit, true
	}
	if !ok {
		return nil
	}
	program, missing := unresolvedSigningProgram(opts.ExtraConfig)
	if !missing {
		return nil
	}
	return &SigningUnsupportedError{
		Detail: fmt.Sprintf("signed %s requested; signing program %q is not on PATH", subject, program),
	}
}

func signingRequested(args []string, extraConfig []string) (signingSubject, bool) {
	subject, rest, ok := signingSubcommand(args)
	if !ok {
		return "", false
	}
	if requested, explicit := signFlagRequest(subject, rest); explicit {
		return subject, requested
	}
	return subject, configEnablesSigning(subject, extraConfig)
}

func signingSubcommand(args []string) (signingSubject, []string, bool) {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			return "", nil, false
		}
		if gitGlobalOptionsWithValue[arg] {
			i++
			continue
		}
		if strings.HasPrefix(arg, "-") {
			continue
		}
		subject, ok := signingCommands[arg]
		if !ok {
			return "", nil, false
		}
		return subject, args[i+1:], true
	}
	return "", nil, false
}

// subcommandOptionsWithValue consume the following token as data (e.g. commit
// messages), never as a signing flag.
var subcommandOptionsWithValue = map[string]bool{
	"-m":                   true,
	"--message":            true,
	"-F":                   true,
	"--file":               true,
	"-C":                   true,
	"--reuse-message":      true,
	"-c":                   true,
	"--reedit-message":     true,
	"-t":                   true,
	"--template":           true,
	"--author":             true,
	"--date":               true,
	"--cleanup":            true,
	"--fixup":              true,
	"--squash":             true,
	"--trailer":            true,
	"--pathspec-from-file": true,
}

// The last explicit signing flag wins.
func signFlagRequest(subject signingSubject, args []string) (requested, explicit bool) {
	flags := signingFlags[subject]
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		if subcommandOptionsWithValue[arg] {
			i++
			continue
		}
		switch {
		case matchesAny(arg, flags.off, nil):
			requested, explicit = false, true
		case matchesAny(arg, flags.exact, flags.prefix):
			requested, explicit = true, true
		}
	}
	return requested, explicit
}

func matchesAny(arg string, exact, prefixes []string) bool {
	for _, e := range exact {
		if arg == e {
			return true
		}
	}
	for _, p := range prefixes {
		if len(arg) > len(p) && strings.HasPrefix(arg, p) {
			return true
		}
	}
	return false
}

func configEnablesSigning(subject signingSubject, extraConfig []string) bool {
	key := signingConfigKeys[subject]
	enabled := false
	for _, kv := range extraConfig {
		name, value, hasValue := strings.Cut(strings.TrimSpace(kv), "=")
		if !strings.EqualFold(strings.TrimSpace(name), key) {
			continue
		}
		// A key without "=" means true.
		enabled = !hasValue || gitConfigTrue(value)
	}
	return enabled
}

func gitConfigTrue(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "true", "yes", "on", "1":
		return true
	default:
		return false
	}
}

var signingProgramDefaults = map[string]string{
	"openpgp": "gpg",
	"ssh":     "ssh-keygen",
	"x509":    "gpgsm",
}

const defaultSigningFormat = "openpgp"

// HostSigningConfig holds user-owned global signing settings read from the
// user's global gitconfig, never from repository-local .git/config.
type HostSigningConfig struct {
	Format               string
	SigningKey           string
	Program              string
	OpenPGPProgram       string
	SSHProgram           string
	X509Program          string
	SSHDefaultKeyCommand string
}

// hostSigningConfigEntries translates user-owned global signing settings into
// command-line -c overrides that outrank repository-local .git/config so an
// untrusted repository cannot hijack signing format or signer program paths.
func hostSigningConfigEntries(cfg HostSigningConfig) []string {
	format := strings.ToLower(strings.TrimSpace(cfg.Format))
	if format == "" {
		format = defaultSigningFormat
	}
	openpgpProg := strings.TrimSpace(cfg.Program)
	if openpgpProg == "" {
		openpgpProg = signingProgramDefaults[defaultSigningFormat]
	}
	explicitOpenPGP := strings.TrimSpace(cfg.OpenPGPProgram)
	if explicitOpenPGP == "" {
		explicitOpenPGP = openpgpProg
	}
	sshProg := strings.TrimSpace(cfg.SSHProgram)
	if sshProg == "" {
		sshProg = signingProgramDefaults["ssh"]
	}
	x509Prog := strings.TrimSpace(cfg.X509Program)
	if x509Prog == "" {
		x509Prog = signingProgramDefaults["x509"]
	}
	entries := []string{
		"gpg.format=" + format,
		"gpg.program=" + openpgpProg,
		"gpg.openpgp.program=" + explicitOpenPGP,
		"gpg.ssh.program=" + sshProg,
		"gpg.x509.program=" + x509Prog,
		"gpg.ssh.defaultKeyCommand=" + strings.TrimSpace(cfg.SSHDefaultKeyCommand),
		// Always pin user.signingkey (even when empty) so repository-local
		// .git/config cannot supply a fallback signing key.
		"user.signingkey=" + strings.TrimSpace(cfg.SigningKey),
	}
	return entries
}

func hasTrustedSigningIdentity(cfg HostSigningConfig, extraConfig []string) bool {
	if strings.TrimSpace(cfg.SigningKey) != "" || strings.TrimSpace(cfg.SSHDefaultKeyCommand) != "" {
		return true
	}
	return strings.TrimSpace(configValue(extraConfig, "user.signingkey")) != "" ||
		strings.TrimSpace(configValue(extraConfig, "gpg.ssh.defaultKeyCommand")) != ""
}

// unresolvedSigningProgram resolves the configured or format-default program.
func unresolvedSigningProgram(extraConfig []string) (string, bool) {
	format := strings.ToLower(strings.TrimSpace(configValue(extraConfig, "gpg.format")))
	if format == "" {
		format = defaultSigningFormat
	}
	program := strings.TrimSpace(configValue(extraConfig, "gpg."+format+".program"))
	if program == "" && format == defaultSigningFormat {
		// OpenPGP also accepts the unqualified setting.
		program = strings.TrimSpace(configValue(extraConfig, "gpg.program"))
	}
	if program == "" {
		known, ok := signingProgramDefaults[format]
		if !ok {
			return "gpg." + format + ".program", true
		}
		program = known
	}
	if _, err := exec.LookPath(program); err != nil {
		return program, true
	}
	return program, false
}

func configValue(extraConfig []string, key string) string {
	out := ""
	for _, kv := range extraConfig {
		name, value, hasValue := strings.Cut(strings.TrimSpace(kv), "=")
		if !hasValue || !strings.EqualFold(strings.TrimSpace(name), key) {
			continue
		}
		out = strings.TrimSpace(value)
	}
	return out
}
