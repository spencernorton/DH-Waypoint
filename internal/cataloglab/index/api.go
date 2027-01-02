//go:build cataloglab

// Package index retrieves candidates in the offline metadata lab.
// The caller owns authorization. It must abstain on overflow or stale evidence.
package index

import (
	"context"

	lab "github.com/spencernorton/DH-Waypoint/internal/cataloglab"
)

type MatchSet struct {
	Revision uint64
	Entries  []lab.Entry
	Overflow bool
}

// A successful replacement publishes a complete immutable generation. Identical
// revisions and identical content may be loaded again. Different content for
// an existing revision is an error. Revoked or changed entries do not survive.
type Catalogue interface {
	Replace(ctx context.Context, revision uint64, entries []lab.Entry) error
	Lookup(ctx context.Context, in lab.Input, limit int) (MatchSet, error)
	Current(revision uint64) bool
}

// Construct an empty index with New() Catalogue. Limit counts edition rows.
