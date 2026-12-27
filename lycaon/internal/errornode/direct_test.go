package errornode_test

import (
	"context"
	"errors"
	"fmt"
	"syscall"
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

type claimsCancellation struct{}

func (claimsCancellation) Error() string { return "interrupted" }
func (claimsCancellation) Is(target error) bool {
	return errors.Is(target, context.Canceled)
}

func TestSameRequiresBareSentinel(t *testing.T) {
	sentinel := context.Canceled
	if !errornode.Same(sentinel, sentinel) || !errornode.Same(syscall.ENOTDIR, syscall.ENOTDIR) {
		t.Fatal("missed a direct cancellation or directory failure")
	}
	joined := aggregate{sentinel}
	if errornode.Same(joined, joined) || errornode.Same(nil, nil) {
		t.Fatal("accepted a noncomparable or absent sentinel")
	}
	for _, node := range []error{nil, joined, claimsCancellation{}, errors.New(sentinel.Error()), fmt.Errorf("another step: %w", sentinel), errors.Join(sentinel, syscall.ENOTDIR)} {
		if errornode.Same(node, sentinel) {
			t.Fatalf("accepted %T as the cancellation itself", node)
		}
	}
}
