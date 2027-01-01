package git

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"slices"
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

var historyWalkTimeout = ReadCommandTimeout

// historyPath returns a place where the repository's history holds the object;
// a whole tree lies at the empty path.
func historyPath(ctx context.Context, root, object string) (string, bool, error) {
	id, ok := parseObjectID([]byte(object))
	if !ok {
		return "", false, fmt.Errorf("read Git object name %q", object)
	}
	key, cacheable := historyCacheRoot(root)
	state, err := historyState(ctx, root)
	if err != nil {
		return "", false, err
	}
	latestHistory.Lock()
	history := latestHistory.objectHistory
	latestHistory.Unlock()
	if !cacheable || history.root != key || history.state != state {
		history, err = readHistory(ctx, root)
		if err != nil {
			return "", false, err
		}
		after, err := historyState(ctx, root)
		if err != nil {
			return "", false, err
		}
		if current, ok := historyCacheRoot(root); ok != cacheable || current != key || after != state {
			return "", false, fmt.Errorf("git history changed while placing an object")
		}
		if cacheable {
			history.root, history.state = key, state
			latestHistory.Lock()
			latestHistory.objectHistory = history
			latestHistory.Unlock()
		}
	}
	at, found := slices.BinarySearchFunc(history.objects, placedObject{id: id}, comparePlaced)
	if !found {
		return "", false, nil
	}
	return history.names[history.objects[at].name], true, nil
}

// Use the same starting commits as the walk, including commits known only
// through a reflog. Reflog file locations and timestamps are not identities.
func historyState(ctx context.Context, root string) (string, error) {
	var out bytes.Buffer
	_, status, err := gitexec.RunTo(ctx, root, []string{"rev-list", "--all", "--reflog", "--no-walk=unsorted"},
		gitexec.Opts{Profile: gitexec.ProfileHermetic, Timeout: ReadCommandTimeout}, &out)
	if err != nil {
		return "", err
	}
	if status != 0 {
		return "", fmt.Errorf("read Git history tips: status %d", status)
	}
	return out.String(), nil
}

func readHistory(ctx context.Context, root string) (objectHistory, error) {
	var history objectHistory
	var id objectID
	known := map[string]int{}
	err := gitexec.RunRecords(ctx, root, []string{"rev-list", "--all", "--reflog", "--objects", "-z"},
		gitexec.Opts{Profile: gitexec.ProfileHermetic, Timeout: historyWalkTimeout}, func(record []byte) error {
			key, value, field := bytes.Cut(record, []byte("="))
			if !field {
				var ok bool
				id, ok = parseObjectID(record)
				if !ok {
					return fmt.Errorf("invalid Git history object %q", record)
				}
				return nil
			}
			if string(key) != "path" {
				return nil
			}
			at, seen := known[string(value)]
			if !seen {
				at = len(history.names)
				known[string(value)] = at
				history.names = append(history.names, string(value))
			}
			history.objects = append(history.objects, placedObject{id: id, name: at})
			return nil
		})
	if err != nil {
		return objectHistory{}, err
	}
	slices.SortFunc(history.objects, comparePlaced)
	return history, nil
}
