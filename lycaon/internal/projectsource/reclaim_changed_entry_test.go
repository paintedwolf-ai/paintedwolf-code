package projectsource

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/desktoptrash"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textfile"
)

// beforeTransaction runs once between a read and the transaction that follows it.
type beforeTransaction struct {
	db.Handle
	run func()
}

func (h *beforeTransaction) BeginTx(ctx context.Context, options *sql.TxOptions) (*sql.Tx, error) {
	if run := h.run; run != nil {
		h.run = nil
		run()
	}
	return h.Handle.BeginTx(ctx, options)
}

// Reclaiming space judges the history as it read it. An entry that was undone
// in the meantime keeps its new receipt, and no copy is removed.
func TestReclaimLeavesAnEntryThatWasUndoneMeanwhile(t *testing.T) {
	service, project, root, _ := sourceMutationFixture(t)
	testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(root, "entry"), []byte("retained"), 0o600))
	id, err := service.RemoveEntry(t.Context(), agentRemoval(t, project, "entry", textfile.SHA256([]byte("retained"))))
	testutil.FailErr(t, "remove file", err)
	testutil.FailErr(t, "measure the copy", service.WaitReclamation(t.Context()))
	testutil.FailErr(t, "stop reclaiming in the background", service.Close())
	entries, err := loadHistoryReclaimEntries(t.Context(), service.History)
	testutil.FailErr(t, "read history", err)
	slot := entries[0].undoPlan.NativeTrash.Receipt.Path
	service.History.SetRecoveryQuotaBytes(1)

	database := service.History.db
	service.History.db = &beforeTransaction{Handle: database, run: func() {
		tx, err := database.BeginTx(t.Context(), nil)
		testutil.FailErr(t, "begin undo", err)
		undo := sourceMutationPlan{
			Kind: "restore", HistoryEntryID: id, HistoryTransition: "undo", DestinationIdentity: "restored",
			NativeTrash: &sourceTrashRecovery{Receipt: desktoptrash.Receipt{Path: "after undo"}},
		}
		testutil.FailErr(t, "undo", commitSourceHistoryTx(t.Context(), tx, undo, nil, 0, time.Now().UTC()))
		testutil.FailErr(t, "commit undo", tx.Commit())
	}}
	if err := reclaimMovedAsideRecovery(t.Context(), service); !errors.Is(err, ErrSourceHistoryChanged) {
		t.Errorf("reclaimed from an old copy of the history: %v", err)
	}

	service.History.db = database
	after, err := loadHistoryReclaimEntries(t.Context(), service.History)
	testutil.FailErr(t, "read history again", err)
	if got := after[0].redoPlan.NativeTrash; got.Receipt.Path != "after undo" || got.Reclaiming {
		t.Errorf("the undo's receipt became %+v", got)
	}
	if after[0].undoPlan.NativeTrash.Reclaiming {
		t.Error("an undone entry is marked as reclaimed")
	}
	if _, err := os.Lstat(slot); err != nil {
		t.Errorf("the copy was removed: %v", err)
	}
}
