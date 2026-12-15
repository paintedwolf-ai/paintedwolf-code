package sessions

import "context"

// ForgetProject removes the project's roots and its retained file evidence
// after any in-flight pass has stopped publishing.
func (c *credentialFiles) ForgetProject(ctx context.Context, project string) error {
	if !c.indexing() {
		return nil
	}
	i := c.index
	ctx, finish, err := i.work.Begin(ctx)
	if err != nil {
		return err
	}
	defer finish()
	i.mu.Lock()
	i.forgotten[project] = struct{}{}
	var detached []*credentialRoot
	var anchors []*pinnedRootAnchor
	for _, root := range i.roots {
		if root.projectID == project {
			detached = append(detached, root)
			if a := i.detach(root); a != nil {
				anchors = append(anchors, a)
			}
		}
	}
	i.mu.Unlock()
	releaseOwnerAnchors(anchors)
	releases := make([]func(), 0, len(detached))
	defer func() {
		for _, release := range releases {
			release()
		}
	}()
	for _, root := range detached {
		release, err := i.access.Acquire(ctx, root.key())
		if err != nil {
			return err
		}
		releases = append(releases, release)
		i.unregisterRoot(root)
	}
	return c.harvest.ForgetProject(project)
}
