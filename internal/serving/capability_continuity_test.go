package serving

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPublicationGateDefaultUnchangedAndContinuityModes(t *testing.T) {
	cur := strings.Repeat("a", 64)
	prev := strings.Repeat("b", 64)

	// 1. Default strict mode preserves exact single-generation SQL.
	pDef, err := NewPolicy(Config{
		RequiredProcessor:               "synthetic-proc",
		RequiredProcessorArtifactDigest: cur,
	}, []string{"siterip"}, []string{"mkv"})
	require.NoError(t, err)
	require.False(t, pDef.AllowCapabilityContinuity())
	require.Empty(t, pDef.PreviousProcessorArtifactDigest())
	exprDef, ok := pDef.PublicationGateCondition("torrents")
	require.True(t, ok)
	require.Contains(t, exprDef.SQL, "reviewer.execution_generation=review.execution_generation")
	require.NotContains(t, exprDef.SQL, "safety_generation")
	require.Len(t, exprDef.Vars, 3)

	// 2. Blue/green PreviousProcessorArtifactDigest + AllowCapabilityContinuity enforces active pin + revocation_generation!
	pCont, err := NewPolicy(Config{
		RequiredProcessor:               "synthetic-proc",
		RequiredProcessorArtifactDigest: cur,
		PreviousProcessorArtifactDigest: prev,
		AllowCapabilityContinuity:       true,
	}, []string{"siterip"}, []string{"mkv"})
	require.NoError(t, err)
	require.True(t, pCont.AllowCapabilityContinuity())
	require.Equal(t, prev, pCont.PreviousProcessorArtifactDigest())
	exprCont, ok := pCont.PublicationGateCondition("torrents")
	require.True(t, ok)
	require.Contains(t, exprCont.SQL, "reviewer.manifest->'processor'->>'artifact_digest'=?")
	require.Contains(t, exprCont.SQL, "review.execution_generation>=reviewer.revocation_generation")
	require.Contains(t, exprCont.SQL, "reviewer.safety_generation>0 AND reviewer.policy_generation>0")
	require.Len(t, exprCont.Vars, 7)
	require.Equal(t, cur, exprCont.Vars[2])
	require.Equal(t, cur, exprCont.Vars[3])
	require.Equal(t, prev, exprCont.Vars[4])

	// 3. Invalid configs rejected fail-closed.
	for _, broken := range []Config{
		{AllowCapabilityContinuity: true},
		{PreviousProcessorArtifactDigest: prev},
		{RequiredProcessor: "synthetic-proc", RequiredProcessorArtifactDigest: cur, PreviousProcessorArtifactDigest: "not-hex"},
	} {
		_, err := NewPolicy(broken, []string{"siterip"}, []string{"mkv"})
		require.Error(t, err)
	}
}
