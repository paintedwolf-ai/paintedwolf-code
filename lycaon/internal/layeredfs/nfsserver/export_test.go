package nfsserver

// ResetUnstableState loses what a restart loses: writes the client has not committed, and the verifier.
func (s *Server) ResetUnstableState() [8]byte {
	e := s.stability
	e.mu.Lock()
	defer e.mu.Unlock()
	e.pending = make(map[handleKey]*unstableFileState)
	return rotateVerifierLocked(e)
}

func (s *Server) HandleCount() int {
	s.handles.mu.RLock()
	defer s.handles.mu.RUnlock()
	return len(s.handles.byKey)
}

func (s *Server) ActiveConnections() int {
	s.state.mu.RLock()
	defer s.state.mu.RUnlock()
	return len(s.state.conns)
}

func (s *Server) BarrierState() (gatedViews, inFlightViews, handshakes int) {
	if s == nil || s.gate == nil {
		return 0, 0, 0
	}
	s.gate.mu.Lock()
	defer s.gate.mu.Unlock()
	return len(s.gate.gatedVH), len(s.gate.inFlightByVH), len(s.gate.handshakes)
}

// RegisterExport registers an export that needs no mount exchange before it serves files.
func (s *Server) RegisterExport(viewID ViewID, root RootID, token string) (ExportCapability, error) {
	return s.RegisterExportWithUID(viewID, root, token, s.cfg.ExpectedUID, s.cfg.ExpectedGID)
}

// RegisterExportWithUID is RegisterExport for a named user and group.
func (s *Server) RegisterExportWithUID(viewID ViewID, root RootID, token string, uid, gid uint32) (ExportCapability, error) {
	export, err := s.RegisterStagedExportWithUID(viewID, root, token, uid, gid)
	if err != nil {
		return export, err
	}
	s.state.mu.Lock()
	defer s.state.mu.Unlock()
	s.state.exportsByID[export.ExportPath].activated = true
	return export, nil
}

// PendingUnstableStats returns the bytes and chunks viewID has not committed, and the server's total bytes.
func PendingUnstableStats(s *Server, viewID ViewID) (viewBytes, viewChunks, totalBytes int) {
	s.stability.mu.Lock()
	defer s.stability.mu.Unlock()
	return pendingStatsLocked(s.stability, s.handles.ViewHash(viewID))
}
