package errornode_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/errornode"
)

type failure struct{ data []byte }

func (*failure) Error() string { return "failure" }

type aggregate []error

func (aggregate) Error() string     { return "aggregate" }
func (e aggregate) Unwrap() []error { return e }
func (e aggregate) As(target any) bool {
	p, ok := target.(**failure)
	if ok {
		*p = errornode.Direct[*failure](e[0])
	}
	return ok
}

func TestDirectRequiresOriginalPointer(t *testing.T) {
	original := &failure{data: []byte{42}}
	if got := errornode.Direct[*failure](original); got != original {
		t.Fatal("lost the direct failure")
	}
	for _, v := range []error{nil, (*failure)(nil), aggregate{original}, fmt.Errorf("other stage: %w", original), errors.Join(original), errors.Join(errors.New("cleanup"), original)} {
		if got := errornode.Direct[*failure](v); got != nil {
			t.Fatalf("%T accepted as direct", v)
		}
	}
}
