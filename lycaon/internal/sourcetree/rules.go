// Package sourcetree projects shared directory facts through one client's intent.
package sourcetree

import (
	"path"
	"slices"
	"strings"
)

type Address struct {
	WorkspaceKey string
	Root, Path   string
}
type Disclosure struct {
	Open, Recursive bool
	Explicit        bool
}

// Rules share immutable ordered exceptions across presentations.
type Rules struct {
	root  *ruleNode
	roots map[string]Root
}

func addressRootPrefix(address Address) string {
	if address.WorkspaceKey != "" {
		return address.WorkspaceKey + "\x01" + address.Root + "\x00"
	}
	return address.Root + "\x00"
}

func ruleKey(address Address) string { return addressRootPrefix(address) + address.Path }

func (r *Rules) Set(address Address, disclosure Disclosure) {
	if address.WorkspaceKey == "" && r.roots[address.Root].Unavailable {
		return
	}
	key := ruleKey(address)
	previous := findRule(r.root, key)
	entry := ruleValue{address: address, open: disclosure.Open}
	if previous != nil {
		entry.recursive, entry.hasRecursive = previous.value.recursive, previous.value.hasRecursive
	}
	if disclosure.Recursive {
		prefix := addressRootPrefix(address)
		lower, upper := prefix, prefix+"\xff"
		if address.Path != "." {
			lower = key + "/"
			upper = key + "0"
		}
		left, rest := splitRules(r.root, lower)
		_, right := splitRules(rest, upper)
		r.root = mergeRules(left, right)
		entry.recursive, entry.hasRecursive = disclosure.Open, true
	}
	left, rest := splitRules(r.root, key)
	_, right := splitRules(rest, key+"\x00")
	r.root = mergeRules(mergeRules(left, newRule(key, entry)), right)
}

func (r *Rules) At(address Address) Disclosure {
	if address.WorkspaceKey != "" {
		return r.atDefault(address, false)
	}
	return r.atDefault(address, address.Path == "." && !r.roots[address.Root].OnDemand)
}

// folderOpen reports whether a folder and everything above it is open.
func (r *Rules) folderOpen(address Address) bool {
	if _, known := r.roots[address.Root]; !known {
		return false
	}
	for current := address; ; current.Path = path.Dir(current.Path) {
		if !r.At(current).Open {
			return false
		}
		if current.Path == "." {
			return true
		}
	}
}

// workerFolderOpen is folderOpen for a worker's copy of the project, whose only
// root has no row of its own.
func (r *Rules) workerFolderOpen(workspaceKey, capturedRootID, dir string, singleRoot bool) bool {
	if !r.At(Address{WorkspaceKey: workspaceKey, Root: workspaceKey, Path: "."}).Open {
		return false
	}
	for current := dir; ; current = path.Dir(current) {
		if current == "." {
			if singleRoot {
				return true
			}
			return r.At(Address{WorkspaceKey: workspaceKey, Root: capturedRootID, Path: "."}).Open
		}
		if !r.At(Address{WorkspaceKey: workspaceKey, Root: capturedRootID, Path: current}).Open {
			return false
		}
	}
}

func (r *Rules) openWorkerFolders(workspaceKey, capturedRootID string, singleRoot bool) []string {
	var out []string
	if singleRoot || r.At(Address{WorkspaceKey: workspaceKey, Root: capturedRootID, Path: "."}).Open {
		out = append(out, ".")
	}
	visitRules(r.root, func(value ruleValue) {
		if value.address.WorkspaceKey == workspaceKey && value.address.Root == capturedRootID && value.address.Path != "." && value.open {
			if r.workerFolderOpen(workspaceKey, capturedRootID, value.address.Path, singleRoot) {
				out = append(out, value.address.Path)
			}
		}
	})
	return out
}

// limitToRoots drops disclosure rules for project/outside roots leaving the view
// while preserving worker workspace rules.
func (r *Rules) limitToRoots(roots map[string]Root) {
	var removed []string
	visitRules(r.root, func(value ruleValue) {
		if value.address.WorkspaceKey != "" {
			return
		}
		root, exists := roots[value.address.Root]
		if !exists || root.Unavailable || root.OnDemand && value.recursive && value.hasRecursive {
			removed = append(removed, ruleKey(value.address))
		}
	})
	for _, key := range removed {
		left, rest := splitRules(r.root, key)
		_, right := splitRules(rest, key+"\x00")
		r.root = mergeRules(left, right)
	}
	r.roots = roots
}

// limitToRootsAndWorkspaces drops disclosure rules for roots and worker
// workspaces leaving the view.
func (r *Rules) limitToRootsAndWorkspaces(roots map[string]Root, workspaces map[string]WorkerWorkspace) {
	var removed []string
	visitRules(r.root, func(value ruleValue) {
		if value.address.WorkspaceKey != "" {
			if _, exists := workspaces[value.address.WorkspaceKey]; !exists || (value.recursive && value.hasRecursive) {
				removed = append(removed, ruleKey(value.address))
			}
			return
		}
		root, exists := roots[value.address.Root]
		if !exists || root.Unavailable || root.OnDemand && value.recursive && value.hasRecursive {
			removed = append(removed, ruleKey(value.address))
		}
	})
	for _, key := range removed {
		left, rest := splitRules(r.root, key)
		_, right := splitRules(rest, key+"\x00")
		r.root = mergeRules(left, right)
	}
	r.roots = roots
}
func (r *Rules) atDefault(address Address, open bool) Disclosure {
	if address.WorkspaceKey == "" && r.roots[address.Root].Unavailable {
		return Disclosure{}
	}
	exact := findRule(r.root, ruleKey(address))
	result := Disclosure{Open: open}
	for current := address.Path; ; current = path.Dir(current) {
		node := findRule(r.root, ruleKey(Address{WorkspaceKey: address.WorkspaceKey, Root: address.Root, Path: current}))
		if node != nil && node.value.hasRecursive {
			result.Open = node.value.recursive
			result.Recursive = node.value.recursive
			break
		}
		if current == "." {
			break
		}
	}
	if exact != nil {
		result.Open = exact.value.open
		result.Explicit = true
	}
	return result
}

func under(candidate, parent string) bool {
	return candidate == parent || parent == "." || strings.HasPrefix(candidate, parent+"/")
}

// Branches seeks past each child subtree without visiting its descendants.
func (r *Rules) Branches(address Address) []string {
	prefix := addressRootPrefix(address)
	rel := ""
	if address.Path != "." {
		rel = address.Path + "/"
	}
	cursor := prefix + rel
	var out []string
	seen := make(map[string]bool)
	for {
		node := lowerRule(r.root, cursor)
		if node == nil || !strings.HasPrefix(node.key, prefix+rel) {
			break
		}
		if node.value.address.Path == "." {
			cursor = node.key + "\x00"
			continue
		}
		suffix := strings.TrimPrefix(node.value.address.Path, rel)
		child, _, nested := strings.Cut(suffix, "/")
		child = rel + child
		if !seen[child] {
			out = append(out, child)
			seen[child] = true
		}
		cursor = node.key + "\x00"
		if nested {
			cursor = prefix + child + "0"
		}
	}
	return out
}

// The recursive close keeps a boundary's descendants closed too, so opening it
// later shows one level.
var derivedDisclosure = ruleValue{open: false, recursive: false, hasRecursive: true, derived: true}

// recursiveAnchors lists the addresses whose subtrees are open recursively.
func (r *Rules) recursiveAnchors() []Address {
	var anchors []Address
	visitRules(r.root, func(value ruleValue) {
		if value.hasRecursive && value.recursive {
			anchors = append(anchors, value.address)
		}
	})
	return anchors
}

// reconcileDerived makes the derived boundaries exactly wanted, leaving every
// address that carries intent alone.
func (r *Rules) reconcileDerived(wanted map[Address]bool) {
	var stale []string
	visitRules(r.root, func(value ruleValue) {
		if value.derived && !wanted[value.address] {
			stale = append(stale, ruleKey(value.address))
		}
	})
	for _, key := range stale {
		left, rest := splitRules(r.root, key)
		_, right := splitRules(rest, key+"\x00")
		r.root = mergeRules(left, right)
	}
	for address := range wanted {
		key := ruleKey(address)
		if findRule(r.root, key) != nil {
			continue
		}
		value := derivedDisclosure
		value.address = address
		left, right := splitRules(r.root, key)
		r.root = mergeRules(mergeRules(left, newRule(key, value)), right)
	}
}

// Derived lists the boundaries the host holds closed under recursive rules.
func (r *Rules) Derived() []Address {
	var out []Address
	visitRules(r.root, func(value ruleValue) {
		if value.derived {
			out = append(out, value.address)
		}
	})
	return out
}

// sameIntent reports whether both hold the same published rules.
func (r *Rules) sameIntent(other *Rules) bool {
	if r.root == other.root {
		return true
	}
	published := func(rules *Rules) []ruleValue {
		var out []ruleValue
		visitRules(rules.root, func(value ruleValue) {
			if !value.derived {
				out = append(out, value)
			}
		})
		return out
	}
	return slices.Equal(published(r), published(other))
}

func (r *Rules) Clone() Rules { return *r }
func (r *Rules) count() int {
	if r.root == nil {
		return 0
	}
	return r.root.count
}
func (r *Rules) derivedCount() int {
	if r.root == nil {
		return 0
	}
	return r.root.derived
}
func (r *Rules) bytes() int64 {
	if r.root == nil {
		return 0
	}
	return r.root.bytes
}
