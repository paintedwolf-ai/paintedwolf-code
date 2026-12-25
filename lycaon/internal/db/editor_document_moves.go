package db

import (
	"cmp"
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode"
)

//go:embed move_unfinished_saves.sql
var moveUnfinishedSavesSQL string

// EditorPlace addresses a file or folder that open documents may belong to.
type EditorPlace struct {
	ProjectID, BranchID, RootID, Path string
}

func (p EditorPlace) within(branch EditorPlace) bool {
	return p.ProjectID == branch.ProjectID && p.BranchID == branch.BranchID && p.RootID == branch.RootID
}

func (p EditorPlace) at(path string) EditorPlace {
	p.Path = path
	return p
}

// EditorDocumentMove names a file or folder, where its record had it and where
// the record has it now.
type EditorDocumentMove struct {
	FileID   string
	From, To EditorPlace
	// Gone is set when the entry had already left From before this step, so
	// another file may have taken the path since.
	Gone bool
	At   time.Time
}

// MovedEditorDocument is what a recorded move did to one open document.
type MovedEditorDocument struct {
	ID string
	// Revision is the document's revision after the move.
	Revision int64
	Outcome  EditorMoveOutcome
	// Place is the document's address after the move.
	Place EditorPlace
}

// EditorMoveOutcome tells the documents of a recorded move apart.
type EditorMoveOutcome int

const (
	// EditorDocumentFollowed marks a document that is at its file's new place.
	EditorDocumentFollowed EditorMoveOutcome = iota
	// EditorDocumentStayed marks a document that kept its place because unsaved
	// text holds the new one.
	EditorDocumentStayed
	// EditorDocumentGaveWay marks a document without unsaved text that ended
	// because another file took its place.
	EditorDocumentGaveWay
)

type placedEditorDocument struct {
	id, fileID string
	start, now EditorPlace
	unsaved    bool
	revision   int64
	// carrier is the entry whose move brought the document to now, and order
	// tells the latest arrival.
	carrier string
	order   int
	// stays is set when unsaved text holds the place the document would take.
	stays bool
}

func (d *placedEditorDocument) moves() bool { return d.order > 0 && !d.stays && d.now != d.start }

func (d *placedEditorDocument) place() EditorPlace {
	if d.stays {
		return d.start
	}
	return d.now
}

// MoveEditorDocuments takes the documents of moved entries to their new places.
// The moves are one step: each document follows its own file from the place it
// had before the step, so files that change places keep their documents. A
// document already at a place gives way unless it holds unsaved text; then the
// arriving one stays where it was. foldsCase tells whether a folder treats names
// that differ only in letter case as one.
func MoveEditorDocuments(ctx context.Context, q *Queries, moves []EditorDocumentMove, foldsCase func(EditorPlace) (bool, error)) ([]MovedEditorDocument, error) {
	documents, err := editorDocumentsOfMoves(ctx, q.db, moves)
	if err != nil || len(documents) == 0 {
		return nil, err
	}
	if err := followEntries(ctx, q, documents, moves); err != nil {
		return nil, err
	}
	if !slices.ContainsFunc(documents, (*placedEditorDocument).moves) {
		return nil, nil
	}
	replaced, err := settleEditorPlaces(documents, foldsCase)
	if err != nil {
		return nil, err
	}
	return writeEditorPlaces(ctx, q, documents, replaced, moves[0].At)
}

// editorDocumentsOfMoves reads the documents of each branch of a root once,
// starting with those that something leaves.
func editorDocumentsOfMoves(ctx context.Context, database DBTX, moves []EditorDocumentMove) ([]*placedEditorDocument, error) {
	var out []*placedEditorDocument
	read := map[EditorPlace]bool{}
	add := func(place EditorPlace) error {
		if place = place.at(""); read[place] {
			return nil
		}
		read[place] = true
		documents, err := editorDocumentsIn(ctx, database, place)
		out = append(out, documents...)
		return err
	}
	for _, move := range moves {
		if err := add(move.From); err != nil {
			return nil, err
		}
	}
	if len(out) == 0 {
		return nil, nil
	}
	for _, move := range moves {
		if err := add(move.To); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// followEntries applies the moves in order to the documents' places. A document
// goes only with its own file or with a folder above it.
func followEntries(ctx context.Context, q *Queries, documents []*placedEditorDocument, moves []EditorDocumentMove) error {
	arrived := map[string]EditorPlace{}
	for i, move := range moves {
		place, came := arrived[move.FileID]
		passing := came && place == move.From
		for _, d := range documents {
			below, inside := belowEditorPath(d.now.Path, move.From.Path, false)
			if !inside || !d.now.within(move.From) || passing && d.carrier == "" {
				continue
			}
			if d.carrier != "" && d.carrier != move.FileID && arrived[d.carrier] == move.From {
				continue
			}
			target := move.To
			if below != "" {
				target.Path += "/" + below
			}
			if move.Gone {
				own, err := ownsReturnedFile(ctx, q, d, move, target, moves)
				if err != nil {
					return err
				}
				if !own {
					continue
				}
			}
			d.now, d.carrier, d.order = target, move.FileID, i+1
		}
		arrived[move.FileID] = move.To
	}
	return nil
}

// ownsReturnedFile reports whether the document at a path that an entry left
// earlier is still the document of that entry, or of a file below it. A file
// that held the path before this step has taken the document over; one that
// arrives there in this step brings its own.
func ownsReturnedFile(ctx context.Context, q *Queries, d *placedEditorDocument, move EditorDocumentMove, target EditorPlace, moves []EditorDocumentMove) (bool, error) {
	if slices.ContainsFunc(moves, func(m EditorDocumentMove) bool { return !m.Gone && m.From == d.start }) {
		return false, nil
	}
	successor, err := recordedFileAt(ctx, q, d.start)
	if err != nil || successor.VersionID != "" && successor.FileID != d.fileID && !arrivesAt(moves, successor.FileID, d.start) {
		return false, err
	}
	if d.fileID == move.FileID {
		return true, nil
	}
	file, err := recordedFileAt(ctx, q, target)
	return err == nil && file.FileID == d.fileID, err
}

// arrivesAt reports whether one of the moves brings a file to a place, itself or
// with a folder above it.
func arrivesAt(moves []EditorDocumentMove, fileID string, place EditorPlace) bool {
	return slices.ContainsFunc(moves, func(m EditorDocumentMove) bool {
		below, inside := belowEditorPath(place.Path, m.To.Path, false)
		return inside && place.within(m.To) && (below != "" || m.FileID == fileID)
	})
}

func recordedFileAt(ctx context.Context, q *Queries, place EditorPlace) (SourceBranchHeads, error) {
	head, err := q.GetSourceBranchHeadByPath(ctx, GetSourceBranchHeadByPathParams{
		ProjectID: place.ProjectID, BranchID: place.BranchID, RootID: place.RootID, Path: place.Path,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return SourceBranchHeads{}, nil
	}
	return head, err
}

// settleEditorPlaces marks the documents that must stay, and returns those that
// give way to an arriving one. A document that stays can hold the place another
// one wanted, so it looks again until nothing changes; each round keeps at
// least one more document.
func settleEditorPlaces(documents []*placedEditorDocument, foldsCase func(EditorPlace) (bool, error)) ([]*placedEditorDocument, error) {
	for {
		var replaced []*placedEditorDocument
		changed := false
		rivals, err := editorPlaceRivals(documents, foldsCase)
		if err != nil {
			return nil, err
		}
		for _, group := range rivals {
			var latest *placedEditorDocument
			for _, d := range group {
				if d.moves() && (latest == nil || d.order > latest.order) {
					latest = d
				}
			}
			if latest == nil {
				continue
			}
			for _, d := range group {
				switch {
				case d == latest:
				case !d.unsaved:
					replaced = append(replaced, d)
				case d.moves():
					d.stays, changed = true, true
				default:
					latest.stays, changed = true, true
				}
			}
		}
		if !changed {
			return replaced, nil
		}
	}
}

// editorPlaceRivals groups the documents that would share a place.
func editorPlaceRivals(documents []*placedEditorDocument, foldsCase func(EditorPlace) (bool, error)) ([][]*placedEditorDocument, error) {
	byName := map[EditorPlace][]*placedEditorDocument{}
	var names []EditorPlace
	for _, d := range documents {
		place := d.place()
		name := place.at(foldedName(place.Path))
		if byName[name] == nil {
			names = append(names, name)
		}
		byName[name] = append(byName[name], d)
	}
	var out [][]*placedEditorDocument
	for _, name := range names {
		group := byName[name]
		if len(group) < 2 {
			continue
		}
		folds := false
		if slices.ContainsFunc(group, func(d *placedEditorDocument) bool { return d.place() != group[0].place() }) {
			var err error
			if folds, err = foldsCase(group[0].place()); err != nil {
				return nil, err
			}
		}
		if folds {
			out = append(out, group)
			continue
		}
		for len(group) > 0 {
			place := group[0].place()
			var same, other []*placedEditorDocument
			for _, d := range group {
				if d.place() == place {
					same = append(same, d)
				} else {
					other = append(other, d)
				}
			}
			if len(same) > 1 {
				out = append(out, same)
			}
			group = other
		}
	}
	return out, nil
}

// foldedName is equal for names that strings.EqualFold treats as equal.
func foldedName(name string) string {
	return strings.Map(func(r rune) rune {
		least := r
		for other := unicode.SimpleFold(r); other != r; other = unicode.SimpleFold(other) {
			least = min(least, other)
		}
		return least
	}, name)
}

func writeEditorPlaces(ctx context.Context, q *Queries, documents, replaced []*placedEditorDocument, movedAt time.Time) ([]MovedEditorDocument, error) {
	at := movedAt.UTC().Format(time.RFC3339Nano)
	var out []MovedEditorDocument
	for _, d := range replaced {
		for _, statement := range []string{
			`DELETE FROM source_text_contributions WHERE document_id=?`,
			`DELETE FROM editor_documents WHERE id=?`,
		} {
			if _, err := q.db.ExecContext(ctx, statement, d.id); err != nil {
				return nil, err
			}
		}
		out = append(out, MovedEditorDocument{ID: d.id, Revision: d.revision, Outcome: EditorDocumentGaveWay, Place: d.start})
	}
	leaving := map[EditorPlace]*placedEditorDocument{}
	for _, d := range documents {
		if d.moves() && !slices.Contains(replaced, d) {
			leaving[d.start] = d
		}
	}
	// A place is unique, so a document whose place another one takes in this
	// step waits at a name no file can have.
	for _, d := range documents {
		if next := leaving[d.now]; next != nil && next != d && leaving[d.start] == d {
			if _, err := q.db.ExecContext(ctx, `UPDATE editor_documents SET path='//'||id WHERE id=?`, next.id); err != nil {
				return nil, err
			}
		}
	}
	for _, d := range documents {
		if slices.Contains(replaced, d) {
			continue
		}
		moved := MovedEditorDocument{ID: d.id, Revision: d.revision + 1, Place: d.place()}
		var err error
		switch {
		case d.stays:
			moved.Outcome = EditorDocumentStayed
			err = keepEditorDocument(ctx, q, d.start, d.id, at)
		case leaving[d.start] == d:
			err = placeEditorDocument(ctx, q, d.now, d.id, at)
		default:
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, moved)
	}
	return out, nil
}

// keepEditorDocument leaves a document at the path its file left. The file is
// recorded elsewhere, so its entry no longer speaks for the document.
func keepEditorDocument(ctx context.Context, q *Queries, place EditorPlace, id, at string) error {
	file, err := recordedFileAt(ctx, q, place)
	if err != nil {
		return err
	}
	_, err = q.db.ExecContext(ctx, `UPDATE editor_documents SET absent=?, entry_identity='', revision=revision+1, updated_at=? WHERE id=?`, file.ContentSha256 == "", at, id)
	return err
}

// placeEditorDocument writes the new address, with the file recorded there, to
// the document and to its unfinished saves.
func placeEditorDocument(ctx context.Context, q *Queries, place EditorPlace, id, at string) error {
	file, err := recordedFileAt(ctx, q, place)
	if err != nil {
		return err
	}
	if _, err := q.db.ExecContext(ctx, `UPDATE editor_documents SET branch_id=?, root_id=?, path=?, file_id=COALESCE(NULLIF(?,''),file_id),
 absent=CASE WHEN ? THEN 0 ELSE absent END, revision=revision+1, updated_at=? WHERE id=?`,
		place.BranchID, place.RootID, place.Path, file.FileID, file.ContentSha256 != "", at, id); err != nil {
		return err
	}
	_, err = q.db.ExecContext(ctx, moveUnfinishedSavesSQL, id)
	return err
}

// UnsavedTextAt names the open documents with unsaved text at or below a path,
// except those at or below moving, which are about to leave their own place.
func UnsavedTextAt(ctx context.Context, database DBTX, place EditorPlace, foldsCase bool, moving string) ([]string, error) {
	documents, err := editorDocumentsIn(ctx, database, place)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, d := range documents {
		if _, inside := belowEditorPath(d.start.Path, place.Path, foldsCase); !inside || !d.unsaved {
			continue
		}
		if _, leaves := belowEditorPath(d.start.Path, moving, false); !leaves {
			out = append(out, d.start.Path)
		}
	}
	return out, nil
}

// EditorDocumentsLeftAt lists the paths at or below a place whose open document
// stayed when its file was recorded elsewhere. A document that is there with its
// own file came in the same step.
func EditorDocumentsLeftAt(ctx context.Context, q *Queries, place EditorPlace) ([]string, error) {
	documents, err := editorDocumentsIn(ctx, q.db, place)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, d := range documents {
		if _, inside := belowEditorPath(d.start.Path, place.Path, false); !inside {
			continue
		}
		file, err := recordedFileAt(ctx, q, d.start)
		if err != nil {
			return nil, err
		}
		if file.VersionID == "" || file.FileID != d.fileID {
			out = append(out, d.start.Path)
		}
	}
	return out, nil
}

// editorDocumentsIn lists the documents of one branch of a root, in order of path.
func editorDocumentsIn(ctx context.Context, database DBTX, place EditorPlace) ([]*placedEditorDocument, error) {
	rows, err := database.QueryContext(ctx, `SELECT id, file_id, path, revision, `+UnsavedEditorText+` FROM editor_documents
 WHERE project_id=? AND branch_id=? AND root_id=?`, place.ProjectID, place.BranchID, place.RootID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []*placedEditorDocument
	for rows.Next() {
		d := new(placedEditorDocument)
		var path string
		if err := rows.Scan(&d.id, &d.fileID, &path, &d.revision, &d.unsaved); err != nil {
			return nil, err
		}
		d.start = place.at(path)
		d.now = d.start
		out = append(out, d)
	}
	slices.SortFunc(out, func(a, b *placedEditorDocument) int { return cmp.Compare(a.start.Path, b.start.Path) })
	return out, rows.Err()
}

// belowEditorPath returns what follows folder in path, empty for folder itself.
func belowEditorPath(path, folder string, foldsCase bool) (string, bool) {
	if folder == "" {
		return "", false
	}
	if below, inside := strings.CutPrefix(path, folder); inside && (below == "" || below[0] == '/') {
		return strings.TrimPrefix(below, "/"), true
	}
	if !foldsCase {
		return "", false
	}
	names, above := strings.Split(path, "/"), strings.Split(folder, "/")
	if len(names) < len(above) {
		return "", false
	}
	for i, name := range above {
		if !strings.EqualFold(names[i], name) {
			return "", false
		}
	}
	return strings.Join(names[len(above):], "/"), true
}
