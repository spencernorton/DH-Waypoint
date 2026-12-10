package search_test

import (
	"testing"

	"github.com/spencernorton/DH-Waypoint/internal/database/search"
	"github.com/stretchr/testify/require"
)

func TestResolveSkipUnlinkedFromAdmissionMode(t *testing.T) {
	t.Setenv("ADMISSION_MODE", "")
	require.False(t, search.ResolveSkipUnlinked())

	t.Setenv("ADMISSION_MODE", "legacy")
	require.False(t, search.ResolveSkipUnlinked())

	t.Setenv("ADMISSION_MODE", "mapped_only")
	require.True(t, search.ResolveSkipUnlinked())

	t.Setenv("ADMISSION_MODE", "  MAPPED_ONLY ")
	require.True(t, search.ResolveSkipUnlinked())
}
