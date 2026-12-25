package commandsurface

// shells are the programs that read command lines.
var shells = map[string]struct{}{
	"sh": {}, "bash": {}, "zsh": {}, "dash": {}, "ksh": {}, "ash": {}, "fish": {},
}

// IsShell reports whether a program name is that of a known shell.
func IsShell(name string) bool {
	_, ok := shells[name]
	return ok
}
