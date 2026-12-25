package nativeutility

import "strings"

const (
	setuid  = 0o4000
	setgid  = 0o2000
	sticky  = 0o1000
	allMode = 0o7777
)

// SymbolicMode is mode changed by a symbolic permission mode such as
// u=rw,go-w, and false for any other text. A change that names no class applies
// to all of them, whatever the umask. X counts what the changes before it set.
func SymbolicMode(spec string, mode uint32, directory bool) (uint32, bool) {
	for clause := range strings.SplitSeq(spec, ",") {
		actions := strings.TrimLeft(clause, "ugoa")
		who := whoMask(clause[:len(clause)-len(actions)])
		if actions == "" {
			return 0, false
		}
		for actions != "" {
			operator := actions[0]
			end := strings.IndexAny(actions[1:], "+-=") + 1
			if end == 0 {
				end = len(actions)
			}
			bits, ok := permissionBits(actions[1:end], mode, directory || mode&0o111 != 0)
			if !ok {
				return 0, false
			}
			switch operator {
			case '+':
				mode |= bits & who
			case '-':
				mode &^= bits & who
			case '=':
				mode = mode&^who | bits&who
			default:
				return 0, false
			}
			actions = actions[end:]
		}
	}
	return mode, true
}

// whoMask holds the bits that a change for the named classes may touch.
func whoMask(who string) uint32 {
	if who == "" {
		return allMode
	}
	var mask uint32
	for _, class := range who {
		switch class {
		case 'u':
			mask |= setuid | 0o700
		case 'g':
			mask |= setgid | 0o070
		case 'o':
			mask |= sticky | 0o007
		case 'a':
			mask |= allMode
		}
	}
	return mask
}

// permissionBits is a permission list for every class at once: letters, or one
// class whose permissions are copied from mode.
func permissionBits(list string, mode uint32, executable bool) (uint32, bool) {
	switch list {
	case "u":
		return (mode >> 6 & 7) * 0o111, true
	case "g":
		return (mode >> 3 & 7) * 0o111, true
	case "o":
		return (mode & 7) * 0o111, true
	}
	var bits uint32
	for _, letter := range list {
		switch letter {
		case 'r':
			bits |= 0o444
		case 'w':
			bits |= 0o222
		case 'x':
			bits |= 0o111
		case 'X':
			if executable {
				bits |= 0o111
			}
		case 's':
			bits |= setuid | setgid
		case 't':
			bits |= sticky
		default:
			return 0, false
		}
	}
	return bits, true
}
