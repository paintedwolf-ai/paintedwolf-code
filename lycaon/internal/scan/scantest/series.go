package scantest

import (
	"context"

	"github.com/lycaon/lycaon/internal/scan"
)

// SetSeries makes row the stored series of its scanner, whatever was there.
func SetSeries(ctx context.Context, store *scan.SeriesStore, row scan.SeriesRow) error {
	return store.ChangeSeries(ctx, func(stored *scan.SeriesRow) bool {
		*stored = row
		return true
	}, &scan.SeriesRow{CanonicalPath: row.CanonicalPath, ScannerID: row.ScannerID})
}
