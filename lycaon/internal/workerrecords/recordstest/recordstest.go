// Package recordstest opens worker record stores that size message pages with
// the stock pack.
package recordstest

import (
	"context"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/workerrecords"
)

var stockFraming = sync.OnceValues(func() (workerrecords.MessageFraming, error) {
	catalog, err := extpacks.CatalogForConsumers()
	if err != nil {
		return workerrecords.MessageFraming{}, err
	}
	registry, err := anchor.LoadRegistryFromConfigRootWithCatalog(catalog)
	if err != nil {
		return workerrecords.MessageFraming{}, err
	}
	engine, err := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{Catalog: catalog}).Snapshot()
	if err != nil {
		return workerrecords.MessageFraming{}, err
	}
	return inject.MeasureMessageFraming(context.Background(), registry, prompts.NewInjectRenderer(engine))
})

// StockFraming returns the framing measured from the stock pack.
func StockFraming(t testing.TB) workerrecords.MessageFraming {
	t.Helper()
	framing, err := stockFraming()
	if err != nil {
		t.Fatalf("measure stock message framing: %v", err)
	}
	return framing
}

// New returns a store over handle that knows the stock pack's framing.
func New(t testing.TB, handle db.Handle) *workerrecords.Store {
	t.Helper()
	framing := StockFraming(t)
	records := workerrecords.New(handle)
	records.Messages.SetFraming(func(context.Context) (workerrecords.MessageFraming, error) { return framing, nil })
	return records
}
