package workspace

import "github.com/lycaon/lycaon/internal/layeredfs/adapter"

type folderState uint8

const (
	folderUnknown folderState = iota
	folderUnfinished
	folderMaterialized
	folderMounted
	folderSettled
	folderCleared
)

// A skeleton has no kind until preparation finishes. Settlement proves
// the runtime is gone, never that the folder contains a complete copy.
func (m JobMeta) folderState() folderState {
	if m.FormatVersion != JobMetaFormatV1 && m.FormatVersion != JobMetaFormatV2 {
		return folderUnknown
	}
	if p := m.Release; p != nil {
		if p.Identity == "" || p.Digest == "" || m.Preparing != "" {
			return folderUnknown
		}
		if p.Evicted {
			if m.SnapshotComplete {
				return folderUnknown
			}
			return folderCleared
		}
	}
	if !m.SnapshotComplete {
		if m.Settled || m.Release != nil {
			return folderSettled
		}
		return folderUnfinished
	}
	if m.Settled || m.Preparing != "" {
		return folderUnknown
	}
	switch m.PreparationKind {
	case adapter.PreparationMounted:
		return folderMounted
	case adapter.PreparationMaterialized:
		return folderMaterialized
	case "":
		if m.FormatVersion == JobMetaFormatV1 {
			return folderMaterialized
		}
	}
	return folderUnknown
}

func (s folderState) finished() bool {
	return s == folderMaterialized || s == folderMounted
}

func (m *JobMeta) finishSnapshot() {
	m.SnapshotComplete, m.Settled, m.Preparing = true, false, ""
}

func (m *JobMeta) markSettled() {
	m.SnapshotComplete, m.Settled = false, true
}
