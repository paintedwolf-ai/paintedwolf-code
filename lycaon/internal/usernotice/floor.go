package usernotice

import (
	"fmt"
	"reflect"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/config"
)

// stockConfig parses the notices built into the program once.
var stockConfig = sync.OnceValues(func() (*Config, error) {
	ents, err := config.List(config.UserNoticesDir)
	if err != nil {
		return nil, fmt.Errorf("read embedded user notices: %w", err)
	}
	out := &Config{UserNotices: make(map[string]Entry, len(ents))}
	for _, ent := range ents {
		stem, isYAML := strings.CutSuffix(ent.Name(), ".yaml")
		if ent.IsDir() || !isYAML {
			continue
		}
		data, err := config.Read(config.UserNoticesDir.Join(ent.Name()))
		if err != nil {
			return nil, fmt.Errorf("read embedded %s: %w", ent.Name(), err)
		}
		if stem == defaultsStem {
			out.Defaults, err = ParseDefaults(data)
		} else {
			out.UserNotices[stem], err = ParseEntry(data)
		}
		if err != nil {
			return nil, fmt.Errorf("parse embedded %s: %w", ent.Name(), err)
		}
	}
	return out, nil
})

// StockCatalog is the catalog built into the program, for a server that runs
// before any pack is loaded.
func StockCatalog() (*Catalog, error) {
	cfg, err := stockConfig()
	if err != nil {
		return nil, err
	}
	return NewCatalog(cfg), nil
}

// enforceNotificationFloor preserves embedded placement.
func enforceNotificationFloor(code string, entry Entry) error {
	stock, err := stockConfig()
	if err != nil {
		return err
	}
	stockEntry, isStock := stock.UserNotices[code]
	if !isStock {
		// New codes own their placement.
		return nil
	}
	want := stockEntry.Notification
	if !reflect.DeepEqual(want, entry.Notification) {
		return fmt.Errorf(
			"notification is host-managed for stock code %q and cannot be overridden (want %s, got %s)",
			code, describeNotification(want), describeNotification(entry.Notification),
		)
	}
	return nil
}

func describeNotification(n *Notification) string {
	if n == nil {
		return "none"
	}
	if !n.IsConditional() {
		return fmt.Sprintf("tier=%s scope=%s", n.Tier, n.Scope)
	}
	parts := make([]string, 0, len(n.Resolutions))
	for _, r := range n.Normalized() {
		parts = append(parts, fmt.Sprintf("%s:tier=%s,scope=%s", r.ID, r.Tier, r.Scope))
	}
	return fmt.Sprintf("discriminator=%s [%s]", n.Discriminator, strings.Join(parts, " "))
}
