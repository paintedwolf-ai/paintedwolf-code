package repochange

type publicationKey struct {
	root       string
	generation uint64
}

// PublicationAfter returns the completion channel for an event publishing
// the generation immediately after prior. A dirty epoch with no publication
// still requires reconciliation.
func PublicationAfter(root string, prior Epoch) <-chan struct{} {
	if prior.BootID != epochBoot {
		return nil
	}
	root = physicalDir(root)
	epochMu.Lock()
	defer epochMu.Unlock()
	return publishing[publicationKey{root: root, generation: prior.Value + 1}]
}

func beginPublication(root string, done chan struct{}) Epoch {
	epochMu.Lock()
	defer epochMu.Unlock()
	epoch := advance(root)
	publishing[publicationKey{root: root, generation: epoch.Value}] = done
	return epoch
}

func finishPublication(root string, epoch Epoch, done chan struct{}) {
	epochMu.Lock()
	defer epochMu.Unlock()
	delete(publishing, publicationKey{root: root, generation: epoch.Value})
	close(done)
}
