package workerrecords

import (
	"fmt"
	"strings"
)

// TextListError names the first invalid entry, or -1 for a non-list.
type TextListError struct {
	Index int
}

func (e *TextListError) Error() string {
	if e.Index < 0 {
		return "expected an array"
	}
	return fmt.Sprintf("expected nonempty text at index %d", e.Index)
}

// TextList validates an entire worker instruction list without changing its
// source. Nil means absent, while a supplied empty list stays non-nil.
func TextList(raw any) ([]string, error) {
	var items []string
	switch values := raw.(type) {
	case nil:
		return nil, nil
	case []any:
		if values == nil {
			return nil, nil
		}
		items = make([]string, len(values))
		for i, value := range values {
			items[i], _ = value.(string)
		}
	case []string:
		if values == nil {
			return nil, nil
		}
		items = append([]string{}, values...)
	default:
		return nil, &TextListError{Index: -1}
	}
	for i, item := range items {
		items[i] = strings.TrimSpace(item)
		if items[i] == "" {
			return nil, &TextListError{Index: i}
		}
	}
	return items, nil
}
