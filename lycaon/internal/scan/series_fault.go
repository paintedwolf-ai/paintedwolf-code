package scan

import (
	"sort"

	"github.com/lycaon/lycaon/internal/db"
	scancatalog "github.com/lycaon/lycaon/internal/scan/catalog"
)

type seriesRuntimeKey struct {
	canonicalPath string
	scannerID     string
}

type seriesRuntimeState struct {
	consecutiveFailures         int
	unavailableReason           scancatalog.ConfigFaultReason
	unavailableDetail           string
	unavailableContractIdentity string
}

// Unavailable reports whether the series is paused due to a permanent scanner configuration fault.
func (row SeriesRow) Unavailable() bool {
	return row.UnavailableReason != "" || row.UnavailableDetail != ""
}

func (s *SeriesStore) isUnavailable(canonicalPath, scannerID string) bool {
	if s == nil {
		return false
	}
	raw, ok := s.runtimeStates.Load(seriesRuntimeKey{
		canonicalPath: canonicalPath, scannerID: scannerID,
	})
	if !ok {
		return false
	}
	state, ok := raw.(seriesRuntimeState)
	return ok && (state.unavailableReason != "" || state.unavailableDetail != "")
}

// ClearUnavailable resets any recorded permanent scanner configuration fault.
func (row *SeriesRow) ClearUnavailable() {
	if row == nil {
		return
	}
	row.UnavailableReason = ""
	row.UnavailableDetail = ""
	row.UnavailableContractIdentity = ""
}

func seriesFromDB(s *SeriesStore, row db.ScanSeries) (SeriesRow, error) {
	out, err := seriesFromRow(row)
	if err != nil {
		return SeriesRow{}, err
	}
	applySeriesRuntimeState(s, &out)
	return out, nil
}

func applySeriesRuntimeState(s *SeriesStore, row *SeriesRow) {
	if s == nil || row == nil {
		return
	}
	raw, ok := s.runtimeStates.Load(seriesRuntimeKey{
		canonicalPath: row.CanonicalPath, scannerID: row.ScannerID,
	})
	if !ok {
		return
	}
	state := raw.(seriesRuntimeState)
	row.ConsecutiveFailures = state.consecutiveFailures
	row.UnavailableReason = state.unavailableReason
	row.UnavailableDetail = state.unavailableDetail
	row.UnavailableContractIdentity = state.unavailableContractIdentity
}

func storeSeriesRuntimeState(s *SeriesStore, row SeriesRow) {
	if s == nil {
		return
	}
	key := seriesRuntimeKey{
		canonicalPath: row.CanonicalPath, scannerID: row.ScannerID,
	}
	if row.ConsecutiveFailures <= 0 && !row.Unavailable() {
		s.runtimeStates.Delete(key)
		return
	}
	s.runtimeStates.Store(key, seriesRuntimeState{
		consecutiveFailures:         max(row.ConsecutiveFailures, 0),
		unavailableReason:           row.UnavailableReason,
		unavailableDetail:           row.UnavailableDetail,
		unavailableContractIdentity: row.UnavailableContractIdentity,
	})
}

func finishUpsertSeries(s *SeriesStore, row SeriesRow, err error) error {
	if err == nil && s != nil {
		storeSeriesRuntimeState(s, row)
		s.Changed.Notify()
	}
	return err
}

func finishDeleteSeries(s *SeriesStore, canonicalPath, scannerID string, err error) error {
	if err == nil && s != nil {
		s.runtimeStates.Delete(seriesRuntimeKey{
			canonicalPath: canonicalPath, scannerID: scannerID,
		})
	}
	return err
}

// UnavailableSeriesPaths returns canonical project paths with at least one unavailable series.
func UnavailableSeriesPaths(s *SeriesStore) []string {
	if s == nil {
		return nil
	}
	seen := make(map[string]struct{})
	s.runtimeStates.Range(func(k, v any) bool {
		key := k.(seriesRuntimeKey)
		state := v.(seriesRuntimeState)
		if state.unavailableReason != "" || state.unavailableDetail != "" {
			seen[key.canonicalPath] = struct{}{}
		}
		return true
	})
	if len(seen) == 0 {
		return nil
	}
	out := make([]string, 0, len(seen))
	for path := range seen {
		out = append(out, path)
	}
	sort.Strings(out)
	return out
}
