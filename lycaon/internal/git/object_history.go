package git

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/gitexec"
)

// objectID holds a SHA-256 object name, or a SHA-1 name padded with zeros.
type objectID [32]byte

func parseObjectID(name []byte) (id objectID, ok bool) {
	if len(name) != 40 && len(name) != 64 {
		return id, false
	}
	_, err := hex.Decode(id[:], name)
	return id, err == nil
}

// objectHistory is one place of every object that a commit, a ref or the reflog
// of a repository holds. It holds until a ref or the reflog changes.
type objectHistory struct {
	root, state string
	objects     []placedObject
	names       []string
}

type placedObject struct {
	id   objectID
	name int
}

func comparePlaced(a, b placedObject) int { return bytes.Compare(a.id[:], b.id[:]) }

// latestHistory keeps the history last read; a large repository's takes
// seconds to read and tens of megabytes to hold.
var latestHistory struct {
	sync.Mutex
	objectHistory
}

// historyPath returns a place where the repository's history holds the object;
// a whole tree lies at the empty path.
func historyPath(ctx context.Context, root, object string) (string, bool, error) {
	id, ok := parseObjectID([]byte(object))
	if !ok {
		return "", false, fmt.Errorf("read Git object name %q", object)
	}
	latestHistory.Lock()
	defer latestHistory.Unlock()
	state, err := historyState(ctx, root)
	if err != nil {
		return "", false, err
	}
	if latestHistory.root != root || latestHistory.state != state {
		history, err := readHistory(ctx, root)
		if err != nil {
			return "", false, err
		}
		history.root, history.state = root, state
		latestHistory.objectHistory = history
	}
	at, found := slices.BinarySearchFunc(latestHistory.objects, placedObject{id: id}, comparePlaced)
	if !found {
		return "", false, nil
	}
	return latestHistory.names[latestHistory.objects[at].name], true, nil
}

// historyState identifies the refs and the reflog, which every commit, reset and
// amendment changes.
func historyState(ctx context.Context, root string) (string, error) {
	var out bytes.Buffer
	for _, args := range [][]string{
		{"for-each-ref", "--format=%(objectname) %(refname)"},
		{"rev-parse", "--verify", "--quiet", "HEAD"},
		{"rev-parse", "--path-format=absolute", "--git-path", "logs/HEAD"},
	} {
		_, status, err := gitexec.RunTo(ctx, root, args, gitexec.Opts{Profile: gitexec.ProfileHermetic, Timeout: ReadCommandTimeout}, &out)
		// A repository without a commit has no HEAD.
		if err != nil || status != 0 && args[2] != "--quiet" {
			return "", errors.Join(err, fmt.Errorf("read the state of the Git history: git %s: status %d", args[0], status))
		}
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	log, err := os.Stat(filepath.FromSlash(lines[len(lines)-1]))
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return "", fmt.Errorf("read the state of the Git reflog: %w", err)
	default:
		fmt.Fprintf(&out, "%d %d", log.Size(), log.ModTime().UnixNano())
	}
	return out.String(), nil
}

func readHistory(ctx context.Context, root string) (objectHistory, error) {
	reader := historyReader{known: map[string]int{}}
	_, status, err := gitexec.RunTo(ctx, root, []string{"rev-list", "--all", "--reflog", "--objects"},
		gitexec.Opts{Profile: gitexec.ProfileHermetic, Timeout: ReadCommandTimeout}, &reader)
	if err != nil || status != 0 {
		return objectHistory{}, errors.Join(err, fmt.Errorf("read the Git history: status %d", status))
	}
	slices.SortFunc(reader.objects, comparePlaced)
	return objectHistory{objects: reader.objects, names: reader.names}, nil
}

// historyReader reads the lines "OBJECT PATH". A whole tree has an empty path
// and a commit none.
type historyReader struct {
	objects []placedObject
	names   []string
	known   map[string]int
	pending []byte
}

func (r *historyReader) Write(raw []byte) (int, error) {
	r.pending = append(r.pending, raw...)
	rest := r.pending
	for {
		line, after, whole := bytes.Cut(rest, []byte("\n"))
		if !whole {
			r.pending = append(r.pending[:0], rest...)
			return len(raw), nil
		}
		rest = after
		object, name, placed := bytes.Cut(line, []byte(" "))
		id, ok := parseObjectID(object)
		if !ok || !placed {
			continue
		}
		at, seen := r.known[string(name)]
		if !seen {
			at = len(r.names)
			r.known[string(name)] = at
			r.names = append(r.names, string(name))
		}
		r.objects = append(r.objects, placedObject{id: id, name: at})
	}
}
