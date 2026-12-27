package sqlite

// NewPrivateDriver isolates module namespaces. ReleasePrivateModules must be
// called after closing all statements and connections opened by this driver.
func NewPrivateDriver() *Driver { return &Driver{privateModules: true} }

// ReleasePrivateModules drops the process-global registration references.
// The driver must not be used again. The return value counts removed entries.
func (d *Driver) ReleasePrivateModules() int {
	if !d.privateModules {
		return 0
	}
	vtabModules.mu.Lock()
	defer vtabModules.mu.Unlock()
	n := 0
	for name := range d.modules {
		key := moduleKey{d, name}
		if id, ok := vtabModules.name2id[key]; ok {
			delete(vtabModules.m, id)
			delete(vtabModules.name2id, key)
			n++
		}
	}
	d.modules = nil
	return n
}
