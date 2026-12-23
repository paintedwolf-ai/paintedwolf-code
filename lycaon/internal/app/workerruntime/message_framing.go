package workerruntime

import (
	"context"

	"github.com/lycaon/lycaon/internal/session/catalog"
	"github.com/lycaon/lycaon/internal/workerrecords"
)

// packMessageFraming reads the framing measured when the pack in force loaded.
func packMessageFraming(service *catalog.Service) workerrecords.MessageFramingSource {
	return func(ctx context.Context) (workerrecords.MessageFraming, error) {
		view := service.PublishedDeviceView(ctx)
		if view == nil || view.MessageFraming == nil {
			return workerrecords.MessageFraming{}, workerrecords.ErrNoMessageFraming
		}
		return *view.MessageFraming, nil
	}
}
