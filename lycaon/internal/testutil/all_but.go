package testutil

import "context"

// AllBut releases every worker folder except those that kept names.
func AllBut(kept func(context.Context) (map[string]struct{}, error)) func(context.Context, []string) (map[string]struct{}, error) {
	return func(ctx context.Context, names []string) (map[string]struct{}, error) {
		held, err := kept(ctx)
		if err != nil {
			return nil, err
		}
		released := make(map[string]struct{})
		for _, name := range names {
			if _, ok := held[name]; !ok {
				released[name] = struct{}{}
			}
		}
		return released, nil
	}
}
