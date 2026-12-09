package extpacks

import (
	"crypto/sha256"
	"fmt"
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

var (
	unitTablesMu     sync.Mutex
	sharedUnitTables = map[unitTablesKey]weak.Pointer[unitTables]{}
)

// internUnitTables returns the live table equal to units, or adopts this one.
// Catalogs never mutate their unit maps after Resolve returns.
func internUnitTables(units, loaded map[string]UnitEffective) *unitTables {
	key := unitTablesDigest(units)
	unitTablesMu.Lock()
	defer unitTablesMu.Unlock()
	// Distinct live tables are few; collected ones are dropped as they are found.
	for k, pointer := range sharedUnitTables {
		if pointer.Value() == nil {
			delete(sharedUnitTables, k)
		}
	}
	if shared := sharedUnitTables[key].Value(); shared != nil {
		return shared
	}
	fresh := &unitTables{units: units, loaded: loaded}
	sharedUnitTables[key] = weak.Make(fresh)
	return fresh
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
