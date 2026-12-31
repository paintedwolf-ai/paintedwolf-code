package search

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/sandbox"
)

type prefixPipeOffer struct {
	io.Writer
	sender commandprogram.TypedPipeSender
}

func (o *prefixPipeOffer) NegotiateTypedProducer(context.Context, commandprogram.TypedPipeProducerSpec) (*commandprogram.TypedPipeSender, bool) {
	return &o.sender, true
}

func TestReadtagsPrefixPreloadDefersUnresolvableScopeToOrdinaryLoad(t *testing.T) {
	h := newHarness(t, nil)
	paths := mustPaths(t, h)
	h.owners.Catalog = discoveryCatalog(t)
	// Remove the effective profile after binding the command's working directory.
	h.owners.Revisions.Boundary = sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true}, nil)
	_, wantErr := h.owners.Revisions.Boundary.CompileReadScope(t.Context(), h.root, h.tc.ProfileID())
	if !errors.Is(wantErr, sandbox.ErrUnknownProfile) {
		t.Fatalf("missing profile returned %v, want sandbox.ErrUnknownProfile", wantErr)
	}
	var out bytes.Buffer
	offer := &prefixPipeOffer{Writer: &out}
	offer.sender.Consumer = commandprogram.TypedPipeConsumerSpec{Consumer: "fzf", Delimiter: '\n', ExactField1Prefix: "Target"}
	inv := &invocation{ctx: t.Context(), owners: h.owners, tc: h.tc, paths: paths, rawOutput: offer}
	opts := readtagsOptions{projectTags: true, list: true}
	sender, handled, err := tryReadtagsPreloadTypedPipeline(inv, opts)
	if err != nil || handled || sender != &offer.sender {
		t.Fatalf("preload should defer to ordinary load with the negotiated sender: sender=%p handled=%v err=%v", sender, handled, err)
	}
	file, err := loadProjectTags(inv, opts, nil)
	if file != nil {
		t.Fatalf("ordinary load returned tag data %+v for unresolvable scope, want nil", file)
	}
	if out.Len() != 0 {
		t.Fatalf("unresolvable scope emitted %d bytes to pipe writer, want 0", out.Len())
	}
	var profileErr *sandbox.UnknownProfileError
	if !errors.Is(err, sandbox.ErrUnknownProfile) || !errors.As(err, &profileErr) || profileErr.Profile != h.tc.ProfileID() {
		t.Fatalf("ordinary load returned err=%v, want UnknownProfileError(%q)", err, h.tc.ProfileID())
	}
	// A different error carrying identical text must not satisfy the structured cause check.
	if errors.Is(errors.New(err.Error()), sandbox.ErrUnknownProfile) {
		t.Fatal("plain error text unexpectedly matched sandbox.ErrUnknownProfile")
	}
}
