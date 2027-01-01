package checkpoint

// ConflictCause says why a path needs a choice. The pack words it for the reader.
type ConflictCause string

const (
	CauseBothChanged        ConflictCause = "both_changed"
	CauseEditsOverlap       ConflictCause = "edits_overlap"
	CauseAttributesOverlap  ConflictCause = "attributes_overlap"
	CauseLinkedFilesDiffer  ConflictCause = "linked_files_differ"
	CauseWorkerDeleted      ConflictCause = "worker_deleted"
	CauseProjectDeleted     ConflictCause = "project_deleted"
	CauseBothAdded          ConflictCause = "both_added"
	CauseNoBase             ConflictCause = "no_base"
	CauseSeveralBases       ConflictCause = "several_bases"
	CauseBaseUnreadable     ConflictCause = "base_unreadable"
	CauseBaseDamaged        ConflictCause = "base_damaged"
	CauseUnsupportedKind    ConflictCause = "unsupported_kind"
	CauseReplacedFolderGone ConflictCause = "replaced_folder_gone"
	CauseWorkerFolderOnly   ConflictCause = "worker_folder_only"
	CauseProjectNotFile     ConflictCause = "project_not_file"
	CauseLinkPlaceChanged   ConflictCause = "link_place_changed"
	CauseNotPermitted       ConflictCause = "not_permitted"
	CauseFolderHoldsMore    ConflictCause = "folder_holds_more"
	CauseSamePlace          ConflictCause = "same_place"
	CauseSamePlaceKept      ConflictCause = "same_place_kept"
	CauseTakesFolder        ConflictCause = "takes_folder"
	CauseInTakenFolder      ConflictCause = "in_taken_folder"
	CauseTakesKeptFolder    ConflictCause = "takes_kept_folder"
	CauseInAbsentFolder     ConflictCause = "in_absent_folder"
	CauseInNoFolder         ConflictCause = "in_no_folder"
)
