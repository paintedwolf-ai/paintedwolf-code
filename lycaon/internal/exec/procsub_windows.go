//go:build windows

package exec

// BindProcessSubstitutions is a no-op on Windows.
func BindProcessSubstitutions(_ string, _ []ProcessSubstitutionStream) ([]string, func(), error) {
	return nil, func() {}, nil
}
