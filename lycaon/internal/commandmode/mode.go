// Package commandmode resolves bound native command arguments to their declared catalog effect modes.
package commandmode

import (
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// BoundInvocation names the catalog command and effect mode a command invocation selects.
type BoundInvocation struct {
	Command      string
	Mode         string
	ReadOnlyMode string
}

// Facts are the mode-condition facts of a bound invocation. Every operand
// precedes a pathspec here; owners that split at "--" supply their own.
func Facts(bound commandprogram.BoundArgv) toolcontract.ModeFacts {
	return toolcontract.ModeFacts{
		Option:   func(key string) bool { _, ok := bound.Last(key); return ok },
		Operands: bound.Operands().Values(),
	}
}

// SelectMode returns the effect mode a bound command selects: its one mode,
// the mode its declared conditions select, or the mode of a host selector.
// A sed script's mode needs its parsed program; see SelectSedMode.
func SelectMode(spec toolcontract.CommandSpecification, bound commandprogram.BoundArgv) (string, bool) {
	return selectMode(spec, bound, Facts(bound))
}

func selectMode(spec toolcontract.CommandSpecification, bound commandprogram.BoundArgv, facts toolcontract.ModeFacts) (string, bool) {
	switch spec.ModeSelector {
	case toolcontract.ModeSelectorCurlTransfer:
		return curlModeFromBound(spec, bound), true
	case toolcontract.ModeSelectorFzfInvocation:
		return FzfModeFromBound(bound)
	}
	return spec.SelectMode(facts)
}

// UnresolvedMode returns the declared mode a command takes while SelectMode
// cannot settle its invocation.
func UnresolvedMode(spec toolcontract.CommandSpecification) (string, bool) {
	return spec.UnresolvedMode, spec.UnresolvedMode != ""
}

// SelectModeUnder returns the effect mode a bound command selects when the
// program holds read-only authority or not.
func SelectModeUnder(spec toolcontract.CommandSpecification, bound commandprogram.BoundArgv, readOnly bool) (string, bool) {
	facts := Facts(bound)
	facts.ReadOnlyAuthority = readOnly
	return selectMode(spec, bound, facts)
}

// SelectAuthorityMode returns the mode a command selects under the program's
// authority alone.
func SelectAuthorityMode(spec toolcontract.CommandSpecification, readOnly bool) (string, bool) {
	return spec.SelectMode(toolcontract.ModeFacts{ReadOnlyAuthority: readOnly})
}

// BindSearchArgv binds an invocation whose declared forms take a signed count
// operand (find -depth -2) without reading a negative count as an option, and
// a command under the fzf option grammar with fzf's own parser.
func BindSearchArgv(spec toolcontract.CommandSpecification, argv commandprogram.Fields) (commandprogram.BoundArgv, error) {
	if spec.OptionGrammar == toolcontract.OptionGrammarFzf {
		return bindFzfArgv(argv)
	}
	signed := map[string]bool{}
	for _, form := range spec.Forms {
		if form.SignedCountOperand {
			for _, spelling := range form.Spellings {
				signed[spelling] = true
			}
		}
	}
	if len(signed) == 0 {
		return commandprogram.CatalogBinder{}.Bind(spec, argv)
	}
	var rewritten commandprogram.Fields
	var restore map[int]string
	for i := 1; i+1 < len(argv); i++ {
		if argv[i].Value == "--" {
			break
		}
		next := argv[i+1].Value
		if signed[argv[i].Value] && len(next) > 1 && next[0] == '-' && isASCIIDigits(next[1:]) {
			if rewritten == nil {
				rewritten = append(commandprogram.Fields(nil), argv...)
				restore = map[int]string{}
			}
			restore[i+1] = next
			rewritten[i+1].Value = "+" + next[1:]
		}
	}
	if rewritten == nil {
		return commandprogram.CatalogBinder{}.Bind(spec, argv)
	}
	bound, err := commandprogram.CatalogBinder{}.Bind(spec, rewritten)
	for i := range bound.Items {
		if op := bound.Items[i].Operand; op != nil {
			for _, orig := range restore {
				if op.Value == "+"+orig[1:] {
					op.Value = orig
					break
				}
			}
		}
	}
	return bound, err
}

func isASCIIDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return len(s) > 0
}

// CurlTransferMode classifies a curl invocation from its jar and file-output options.
func CurlTransferMode(managedCookies, hasCaptures bool, destinations ...string) string {
	updatesJar := managedCookies || hasCaptures
	for _, dest := range destinations {
		if dest != "" && dest != "-" && dest != "/dev/null" {
			if updatesJar {
				return "managed-jar-update-to-file"
			}
			return "-o--D--c-to-file"
		}
	}
	if updatesJar {
		return "managed-jar-update"
	}
	return "request"
}

// curlModeFromBound reads the transfer selector's grammar: the managed jar and
// token captures update the jar, and each declared writing option names a
// destination file.
func curlModeFromBound(spec toolcontract.CommandSpecification, bound commandprogram.BoundArgv) string {
	managedCookies := false
	if opt, ok := bound.Last("--managed-cookie-jar"); ok && len(opt.Values) > 0 && opt.Values[0].Value != "" {
		managedCookies = true
	}
	hasCaptures := len(bound.Options("--capture-token")) > 0
	var dests []string
	for _, form := range spec.Forms {
		if !form.Writes {
			continue
		}
		if opt, ok := bound.Last(form.Spellings[0]); ok && len(opt.Values) > 0 {
			dests = append(dests, opt.Values[0].Value)
		}
	}
	return CurlTransferMode(managedCookies, hasCaptures, dests...)
}
