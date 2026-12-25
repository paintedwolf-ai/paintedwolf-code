package nativeutility

import "testing"

// The modes are the ones GNU find 4 makes of each text for -perm.
func TestSymbolicModeMakesWhatGNUFindDoes(t *testing.T) {
	for spec, want := range map[string]uint32{
		"u+x": 0o100, "g+w": 0o020, "+x": 0o111, "a+x": 0o111, "ug+rw": 0o660, "uu+x": 0o100, "u+rr": 0o400,
		"a=r": 0o444, "u=rw,go=r": 0o644, "u=rwx,g-w": 0o700, "u+x,g+x": 0o110,
		"u-w": 0, "u+": 0, "=": 0, "a+x-x": 0, "u+r-w+x": 0o500, "u+x=r": 0o400,
		"u=g": 0, "u=r,g=u": 0o440, "g=u+x": 0o010,
		"a+X": 0, "g+X,u+x": 0o100, "u+x,g+X": 0o110,
		"u+s": 0o4000, "g+s": 0o2000, "o+s": 0, "a+s": 0o6000, "u+s,u=x": 0o100,
		"o+t": 0o1000, "+t": 0o1000, "u+t": 0, "g+t": 0, "a+t,o=x": 0o001,
	} {
		if mode, ok := SymbolicMode(spec, 0, false); !ok || mode != want {
			t.Errorf("%s makes %o, %t; want %o", spec, mode, ok, want)
		}
	}
	for _, spec := range []string{"", "u", "z", "t", "u+z", "+111", "644", "u+x,", ",u+x", "u+x,,g+x", " u+x", "u=rg", "u=gr", "u=gg"} {
		if mode, ok := SymbolicMode(spec, 0, false); ok {
			t.Errorf("%q makes %o", spec, mode)
		}
	}
}
