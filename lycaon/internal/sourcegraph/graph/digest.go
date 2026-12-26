package graph

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strconv"

	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// Hash a length-delimited stream in canonical path order. Metadata-only
// queries never touch inventory, even following a broader query.
func (s *Source) digest(ctx context.Context) (string, error) {
	h := sha256.New()
	for _, f := range s.inventory {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		for _, field := range []string{f.Path, f.Lang, f.Digest, strconv.FormatInt(f.Size, 10), strconv.FormatBool(f.Generated)} {
			h.Write([]byte(strconv.Itoa(len(field)) + ":"))
			h.Write([]byte(field))
		}
	}
	if s.partial {
		h.Write([]byte("partial"))
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// Changes to binding proofs must invalidate saved approvals and previews,
// even when the syntax and projected row values happen to be unchanged.
// This version does not partition immutable syntax or change node IDs.
func (s *Source) bindingVersion() string {
	return fingerprint(s.version, "bindings/v2")
}

// rowRoot starts the identity of every row. It holds what a row is read from
// and who may read it, never which reading: an unchanged file gives the same
// identities to the next command, and a changed file gives new ones.
func (s *Source) rowRoot() string {
	return fingerprint(s.id.RootID, s.id.Visibility, s.version)
}

func (s *Source) snapshot(data rows, inventory, history bool) relation.Snapshot {
	live, base := "metadata", "live"
	version := s.version
	if inventory || history {
		version = s.bindingVersion()
	}
	if inventory {
		live = s.inventoryDigest
	}
	if _, ok := data[packageRelation]; ok {
		live = fingerprint(live, "go.mod", s.requirements.Digest)
	}
	if history {
		base = "history:" + s.baseDigest
	}
	digest := fingerprint("approved-inputs/v1", strconv.Itoa(relation.SchemaVersion), s.id.RootID, s.id.Visibility, s.id.Label, version, live, base)
	return relation.Snapshot{ID: s.id.SnapshotID, Tables: data, ContentDigest: digest}
}
