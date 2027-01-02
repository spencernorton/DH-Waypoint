//go:build cataloglab

package music

import (
	"strings"
	"testing"
)

func TestAllEvidenceRequired(t *testing.T) {
	release := id{Kind: "mb_release", Value: harbourCD.EditionID}
	for _, in := range []input{
		{Name: strings.Repeat("other - ", 15) + "a different album", IDs: []id{release}},
		{Name: strings.Repeat("x", 1024) + " - another album", IDs: []id{release}},
		{IDs: []id{release, {Kind: "mb-release-group", Value: "rg-other"}}},
	} {
		if got := Map(in, shelf); got.WorkID != "" || got.EditionID != "" {
			t.Errorf("conflicting or unread observations: %+v", got)
		}
	}
	found := Map(input{IDs: []id{{Kind: "MusicBrainz Release", Value: harbourCD.EditionID}}}, shelf)
	if found.WorkID != harbourCD.WorkID || found.EditionID != harbourCD.EditionID {
		t.Errorf("valid namespace lost: %+v", found)
	}
	row := harbourCD
	row.WorkID = ""
	if got := Map(input{IDs: []id{release}}, []entry{row}); got.Confidence == high || got.EditionID != "" {
		t.Errorf("catalogue row without group accepted: %+v", got)
	}
}
