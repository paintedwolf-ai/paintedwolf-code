package extpacks

import (
	"crypto/sha256"
	"fmt"
	"runtime"
	"sort"
	"sync"
	"weak"
)

// unitTables is the resolved unit set a catalog reads. Every attached project
// resolves its own catalog, and most resolve to the same units, so equal
// tables are shared while any catalog still holds them.
type unitTables struct {
	units  map[string]UnitEffective
	loaded map[string]UnitEffective
}

type unitTablesKey [sha256.Size]byte

var sharedUnitTables sync.Map // unitTablesKey -> weak.Pointer[unitTables]

// internUnitTables returns the live table equal to units, or adopts this one.
// Catalogs never mutate their unit maps after Resolve returns.
func internUnitTables(units, loaded map[string]UnitEffective) *unitTables {
	key := unitTablesDigest(units)
	fresh := &unitTables{units: units, loaded: loaded}
	for {
		pointer := weak.Make(fresh)
		current, loadedEntry := sharedUnitTables.LoadOrStore(key, pointer)
		if !loadedEntry {
			runtime.AddCleanup(fresh, func(k unitTablesKey) {
				sharedUnitTables.CompareAndDelete(k, pointer)
			}, key)
			return fresh
		}
		existing := current.(weak.Pointer[unitTables])
		if shared := existing.Value(); shared != nil {
			return shared
		}
		sharedUnitTables.CompareAndDelete(key, existing)
	}
}

// unitTablesDigest covers every field of every unit; loaded is the subset of
// units with a loaded or owned status, so units alone determine it.
func unitTablesDigest(units map[string]UnitEffective) unitTablesKey {
	ids := make([]string, 0, len(units))
	for id := range units {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	h := sha256.New()
	field := func(body []byte) {
		_, _ = fmt.Fprintf(h, "%d\x1f", len(body))
		_, _ = h.Write(body)
	}
	str := func(body string) { field([]byte(body)) }
	for _, id := range ids {
		u := units[id]
		str(id)
		str(u.ID)
		str(u.Kind)
		str(u.Title)
		str(string(u.Status))
		str(u.WinnerPackID)
		field(u.Content)
		str(fmt.Sprint(len(u.Contributions)))
		for _, c := range u.Contributions {
			str(c.PackID)
			str(fmt.Sprint(c.Path.IsBundled()))
			str(c.Path.String())
			field(c.Content)
		}
	}
	var key unitTablesKey
	h.Sum(key[:0])
	return key
}
