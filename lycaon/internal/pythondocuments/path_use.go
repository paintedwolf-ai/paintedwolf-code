package pythondocuments

import "context"

// PathUse says for what a store reaches a path.
type PathUse int

const (
	// PathLook shows the program an entry or the names in a folder.
	PathLook PathUse = iota
	// PathContent opens a file whose content ReadRules answers for next.
	PathContent
	// PathReplace finds the state that a change is based on. The program gets no
	// content from it.
	PathReplace
	// PathWrite makes a change that was reviewed.
	PathWrite
	// PathRemove takes an entry away in a change that was reviewed.
	PathRemove
)

type pathUseKey struct{}

func withPathUse(ctx context.Context, use PathUse) context.Context {
	return context.WithValue(ctx, pathUseKey{}, use)
}

func pathUseOf(ctx context.Context) PathUse {
	use, _ := ctx.Value(pathUseKey{}).(PathUse)
	return use
}
