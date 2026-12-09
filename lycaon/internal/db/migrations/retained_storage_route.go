package migrations

import sqlite3 "modernc.org/sqlite/lib"

// BoundedRetainedStorage requires a measured route with reviewed sorter inputs.
func (p Plan) BoundedRetainedStorage() bool {
	return p.retainedStoragePrepared && p.reviewedRetainedRoute()
}

func (p Plan) reviewedRetainedRoute() bool {
	const sourceID = "2026-10-16 14:45:20 555e07ef33f69a0957d24d8e555b702464a131d6f1607f4c3c1e4551e8e6ca76"
	// Declared vocabulary lists recreate the history_busy_projects view and the message search triggers without rewriting rows.
	if len(p.steps) == 11 && p.Target == declaredVocabularyListsStep.To {
		last := p.steps[10]
		if last.ID != declaredVocabularyListsStep.ID || last.Checksum != declaredVocabularyListsStep.Checksum || last.To != p.Target || last.From != declaredVocabularyListsStep.From {
			return false
		}
		p.Target, p.steps = last.From, p.steps[:10]
	}
	// Session entry slots rebuild session_entries and index model outputs by message within the declared write estimate.
	if len(p.steps) == 10 && p.Target == sessionEntrySlotsStep.To {
		last := p.steps[9]
		if last.ID != sessionEntrySlotsStep.ID || last.Checksum != sessionEntrySlotsStep.Checksum || last.To != p.Target || last.From != sessionEntrySlotsStep.From {
			return false
		}
		p.Target, p.steps = last.From, p.steps[:9]
	}
	// Checkpoint family scopes recreates the pending_checkpoint_scopes view without rewriting rows.
	if len(p.steps) == 9 && p.Target == checkpointFamilyScopesStep.To {
		last := p.steps[8]
		if last.ID != checkpointFamilyScopesStep.ID || last.Checksum != checkpointFamilyScopesStep.Checksum || last.To != p.Target || last.From != checkpointFamilyScopesStep.From {
			return false
		}
		p.Target, p.steps = last.From, p.steps[:8]
	}
	// Nullable receipt_handle addition uses a constant default and rewrites no rows.
	if len(p.steps) == 8 && p.Target == watchMatchReceiptStep.To {
		last := p.steps[7]
		if last.ID != watchMatchReceiptStep.ID || last.Checksum != watchMatchReceiptStep.Checksum || last.To != p.Target || last.From != watchMatchReceiptStep.From {
			return false
		}
		p.Target, p.steps = last.From, p.steps[:7]
	}
	// Session delete reclamation decouples source_chat_files and adds an empty tracking table.
	if len(p.steps) == 7 && p.Target == sessionDeleteReclamationsStep.To {
		last := p.steps[6]
		if last.ID != sessionDeleteReclamationsStep.ID || last.Checksum != sessionDeleteReclamationsStep.Checksum || last.To != p.Target || last.From != sessionDeleteReclamationsStep.From {
			return false
		}
		p.Target, p.steps = last.From, p.steps[:6]
	}
	// Folder-variable backfill and receipt allocation have separate write estimates.
	if len(p.steps) == 6 && p.Target == folderVariablesStep.To {
		last := p.steps[5]
		if last.ID != folderVariablesStep.ID || last.Checksum != folderVariablesStep.Checksum || last.To != p.Target || last.From != folderVariablesStep.From {
			return false
		}
		p.Target, p.steps = last.From, p.steps[:5]
	}
	// The receipts table starts empty. Plan.WriteBytes accounts for its
	// allocation and the secret-variable backfill and indexes separately.
	if len(p.steps) == 5 && p.Target == pythonReceiptsStep.To {
		last := p.steps[4]
		if last.ID != pythonReceiptsStep.ID || last.Checksum != pythonReceiptsStep.Checksum || last.To != p.Target || last.From != pythonReceiptsStep.From {
			return false
		}
		p.Target, p.steps = last.From, p.steps[:4]
	}
	if len(p.steps) == 4 && p.Target == secretVariablesStep.To {
		last := p.steps[3]
		if last.ID != secretVariablesStep.ID || last.Checksum != secretVariablesStep.Checksum || last.To != p.Target || last.From != secretVariablesStep.From {
			return false
		}
		p.Target, p.steps = last.From, p.steps[:3]
	}
	if len(p.steps) == 3 && p.Target == progressVerificationStep.To {
		last := p.steps[2]
		if last.ID != progressVerificationStep.ID || last.Checksum != progressVerificationStep.Checksum || last.To != p.Target || last.From != progressVerificationStep.From {
			return false
		}
		p.Target, p.steps = last.From, p.steps[:2]
	}
	if len(p.steps) != 2 || p.Target != (Baseline{Revision: 5, Shape: recoveryFormatTargetShape}) {
		return false
	}
	format := p.steps[1]
	if format.ID != "sealed-recovery-storage" || format.From != ComposedRecoveryFormatSource() || format.To != p.Target || format.Checksum != recoveryFormatChecksum {
		return false
	}
	p.Target, p.steps = format.From, p.steps[:1]
	if sqlite3.SQLITE_SOURCE_ID != sourceID {
		return false
	}
	if p.Source != manifestLayoutSource || p.CopyPlan() == nil || len(p.steps) != 1 {
		return false
	}
	// Manifest inserts maintain their indexes incrementally. Receipt index
	// rebuilds use the measured receipt tree. The evidence, file edit,
	// worker record, and source file request rewrites use their declared
	// write estimates. Briefing and publication indexes start empty.
	// Dropping live_model_outputs and replacing the version reclaim trigger
	// do not rewrite rows. Workflow manifest storage adds an empty table
	// and a constant-default column. Watch and checkout usage storage start empty.
	return p.steps[0].ID == "source-manifests-and-command-records" &&
		p.steps[0].Checksum == "4b5bb0ae1d3cd2dba62a2f58cbe00c0d74e7cae98fe70fc291ea30285b3bdae9"
}
