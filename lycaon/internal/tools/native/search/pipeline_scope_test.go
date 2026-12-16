package search

import (
	"context"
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
	if wantErr == nil {
		t.Fatal("missing profile unexpectedly resolved")
	}
	offer := &prefixPipeOffer{Writer: io.Discard}
	offer.sender.Consumer = commandprogram.TypedPipeConsumerSpec{Consumer: "fzf", Delimiter: '\n', ExactField1Prefix: "Target"}
	inv := &invocation{ctx: t.Context(), owners: h.owners, tc: h.tc, paths: paths, rawOutput: offer}
	opts := readtagsOptions{projectTags: true, list: true}
	sender, handled, err := tryReadtagsPreloadTypedPipeline(inv, opts)
	if err != nil || handled || sender != &offer.sender {
		t.Fatalf("preload should defer to ordinary load with the negotiated sender: sender=%p handled=%v err=%v", sender, handled, err)
	}
	file, err := loadProjectTags(inv, opts, nil)
	if file != nil || err == nil || err.Error() != wantErr.Error() {
		t.Fatalf("ordinary load returned file=%v err=%v, want no data and scope error %v", file != nil, err, wantErr)
	}
}
