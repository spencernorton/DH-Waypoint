//go:build cataloglab

package audioevidence

import (
	"strings"
	"testing"
)

func TestEnglishEvidenceCoversTheWork(t *testing.T) {
	for _, tc := range []struct {
		name  string
		paths []string
		want  bool
	}{
		{"S01 1080p", []string{"01.mkv", "02.mkv", "03 [English Dub].mkv"}, false},
		{"S01 1080p", []string{"01 [English Dub].mkv", "02 [English Dub].mkv"}, true},
		{"S01 1080p English Dub", []string{"01.mkv", "02.mkv"}, true},
		{"S01 1080p English Dub", []string{"01.mkv", "02 Subbed.mkv"}, false},
		{"S01 1080p Dual Audio", []string{"01.mkv", "02 Subbed.mkv"}, false},
		{"S01 1080p", []string{"First - 01 (Dub).mkv", "Second - 02 (Sub).mkv"}, false},
		{"[Hindi] Storm Cloud 1080p Dubbed", nil, false},
		{"[Tamil] Storm Cloud 1080p Dual Audio", nil, false},
		{"Storm Cloud 1080p English Dub Nо English Audio", nil, false},
		{"Storm Cloud 1080p Dual Audio Nο English Track", nil, false},
		{"Storm Cloud 1080p No proper English Dub", nil, false},
		{"Storm Cloud 1080p HC ENG x264", nil, false},
		{"Storm Cloud 1080p Dual Audio (E01-E05)", nil, false},
		{"Storm Cloud 1080p English Dub", []string{"caf\xe9.jpg"}, false},
		{"Storm Cloud 1080p English Dub", make([]string, maxFiles+1), false},
		{"Storm Cloud 1080p English Dub", []string{"movie.mkv", strings.Repeat("z", maxTextBytes+1)}, false},
		{"Storm Cloud 1080p Dual Audio", nil, true},
		{"Storm Cloud 1080p English Dub", []string{"01.mkv", "02.mkv", "Subtitles/English.srt"}, true},
	} {
		m, ok := observeRelease(tc.name, tc.paths, true)
		dec := mustQualify(t, facts{original: "ja", marks: m, allFiles: ok, spoken: []string{"ja"}, modelForeign: true})
		if dec.qualifies() != tc.want || (!ok && dec.state == stateRejected) {
			t.Errorf("%q: %#v %v %#v", tc.name, m, ok, dec)
		}
	}
}
func TestUncertainWorkCannotBeRejectedByMeasurement(t *testing.T) {
	for _, x := range []facts{
		{original: "ja", track: trackNotEnglish, legacyLikely: true, wrongIdentity: true},
		{original: "ja", track: trackNotEnglish, legacyLikely: true},
		{original: "ja", track: trackEnglishCommentaryOnly, legacyLikely: true},
		{original: "ja", modelForeign: true, spoken: []string{"ja"}},
	} {
		d := mustQualify(t, x)
		if d.qualifies() || d.state == stateRejected {
			t.Error(d)
		}
	}
	for _, s := range []string{"eng", "en-US", "", "und", "EN"} {
		for _, held := range []bool{false, true} {
			d := mustQualify(t, facts{original: s, track: trackNotEnglish, score: score(.9), legacyLikely: held, identityVerified: true})
			if d.qualifies() || d.state == stateRejected {
				t.Error(s, d)
			}
		}
	}
}
