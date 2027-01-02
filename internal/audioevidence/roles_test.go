//go:build cataloglab

package audioevidence

import "testing"

func TestMeasuredProgrammeRole(t *testing.T) {
	for _, tc := range []struct {
		tr                      track
		mark, legacy, qualifies bool
	}{
		{trackUnverifiedRole, false, false, false},
		{trackUnverifiedRole, true, false, true}, // release text on its own
		{trackUnverifiedRole, true, true, false},
		{trackEnglishCommentaryOnly, true, false, false},
		{trackEnglishCommentaryOnly, false, false, false},
		{trackEnglishCommentaryOnly, true, true, false},
		{trackEnglishOther, false, true, true}, // independently verified alternate
	} {
		f := facts{original: "fr", track: tc.tr, marks: Marks{English: tc.mark}, allFiles: true, identityVerified: true, sourceVerified: true, holdReviewed: true, legacyLikely: tc.legacy}
		d := mustQualify(t, f)
		if d.qualifies() != tc.qualifies {
			t.Errorf("%+v: %+v", tc, d)
		}
		if tc.tr == trackUnverifiedRole && d.qualifies() && d.reason != "release_mark" {
			t.Errorf("unverified stream credited: %+v", d)
		}
		f.otherHold = true
		if mustQualify(t, f).qualifies() {
			t.Fatal("independent hold lifted")
		}
	}
}
func TestOriginalEnglishMissingOrUnclearTrack(t *testing.T) {
	for _, tr := range []track{trackNotEnglish, trackEnglishCommentaryOnly, trackUnverifiedRole} {
		for _, p := range []float64{0.199999999999, 0.2, 0.200000000001, 1} {
			f := facts{original: "en", track: tr, score: &p}
			if got := mustQualify(t, f).qualifies(); got != (p >= 0.20) {
				t.Errorf("track %d, %.13f: %t", tr, p, got)
			}
			f.legacyLikely = true
			d := mustQualify(t, f)
			if d.qualifies() || d.state == stateRejected && p >= 0.2 {
				t.Errorf("expected unchanged hold: %+v", d)
			}
		}
	}
}
