//go:build cataloglab

package audioevidence

import (
	"slices"
	"strings"
	"testing"
)

// These names and paths are invented. The catalogue lists some English
// dialogue for the work, even when the release has no English audio mark.
func TestMultipartRelease(t *testing.T) {
	const pack = "Copper Kites S03 1080p "
	for _, tc := range []struct {
		label, tag       string
		files            []string
		audio, subtitles bool
	}{
		{"one dub", "", []string{"S03E01 [English Dub].mkv", "S03E02.mkv", "S03E03.eng.srt"}, false, true},
		{"other part foreign", "", []string{"CD1 [English Dub].mkv", "CD2 [French Audio].mkv"}, false, false},
		{"one track for two episodes", "", []string{"S03E01.mkv", "S03E02.mkv", "S03E01.eng.mka"}, false, false},
		{"track belongs to a different episode", "", []string{"S03E02.mkv", "S03E01.eng.mka"}, false, false},
		{"one marked season", "", []string{"S03/English Dub/01.mkv", "S04/01.mkv"}, false, false},
		{"foreign folder", "English Dub", []string{"Japanese Audio/01.mkv", "Japanese Audio/02.mkv"}, false, false},
		{"foreign file", "English Dub", []string{"01.mkv", "02 [French Audio Only].mkv"}, false, false},
		{"exclusive title", "Japanese Audio Only", []string{"English Dub/01.mkv", "English Dub/02.mkv"}, false, false},
		{"exclusive folder", "", []string{"French Audio Only/01 [English Dub].mkv"}, false, false},
		{"extras", "", []string{"01.mkv", "Extras/01 [English Dub].mkv", "Bonus/01.eng.ac3", "01.commentary.eng.mka", "Trailer [English Dub].mkv", "01.eng.srt"}, false, true},
		{"subtitle suffix", "ITA ENG Sub", []string{"01.mkv"}, false, true},
		{"subtitle prefix", "Sub Ita Eng", []string{"01.mkv"}, false, true},
		{"subtitle list", "CHI Sub ITA ENG", []string{"01.mkv"}, false, true},
		{"other dub", "French Dub + Eng Sub", []string{"01.mkv"}, false, true},
		{"other pair", "Dual Audio JPN/FRA", []string{"01.mkv"}, false, false},
		{"voiceover", "RUS MVO", []string{"01.mkv"}, false, false},
		{"dublado", "Dublado", []string{"01.mkv"}, false, false},
		{"catalogue only", "", []string{"01.mkv", "02.mkv"}, false, false},
		{"dub and unspecified subs", "ENG.DUBBED Multi.Sub", []string{"01.mkv", "02.mkv"}, true, false},
		{"each dubbed", "", []string{"01 [English Dub].mkv", "02 [English Dub].mkv", "02.eng.srt"}, true, true},
		{"each dual", "", []string{"01 [Dual Audio ENG+JPN].mkv", "02 [Dual Audio ENG+JPN].mkv"}, true, false},
		{"whole pack dual", "Dual Audio [English + Japanese]", []string{"01.mkv", "02.mkv"}, true, false},
		{"each with track", "", []string{"S03E01.mkv", "S03E02.mkv", "S03E02.eng.mka", "S03E01.eng.mka"}, true, false},
		{"single video with generic english track", "", []string{"Quiet Harbor 2020.mkv", "English.mka"}, true, false},
		{"single episode video with matching track", "", []string{"Quiet Harbor S01E01.mkv", "S01E01.eng.mka"}, true, false},
	} {
		t.Run(tc.label, func(t *testing.T) {
			m, ok := observeRelease(pack+tc.tag, tc.files, true)
			f := facts{original: "ja", spoken: []string{"ja", "en"}, modelForeign: true, marks: m, allFiles: ok}
			d := mustQualify(t, f)
			if d.qualifies() != tc.audio || d.state == stateRejected || d.subs != tc.subtitles {
				t.Fatalf("marks=%+v complete=%t got %+v, want audio=%t subs=%t", m, ok, d, tc.audio, tc.subtitles)
			}
		})
	}
}

func TestMultipartUnreadable(t *testing.T) {
	const name = "Copper Kites S03 1080p English Dub"
	for _, tc := range []struct {
		label    string
		files    []string
		complete bool
	}{
		{"missing", nil, false},
		{"truncated", []string{"01 [English Dub].mkv"}, false},
		{"missing path", []string{"01.mkv", ""}, true},
		{"blank path", []string{"01.mkv", "   "}, true},
		{"invalid path", []string{"01.mkv", "02.\xff.mka"}, true},
		{"over count", slices.Repeat([]string{"01.mkv"}, maxFiles+1), true},
		{"over path length", []string{"01.mkv", strings.Repeat("a", maxTextBytes+1)}, true},
	} {
		t.Run(tc.label, func(t *testing.T) {
			m, ok := observeRelease(name, tc.files, tc.complete)
			f := facts{original: "ja", marks: m, allFiles: ok, spoken: []string{"ja"}, modelForeign: true, measuredSubs: true}
			if d := mustQualify(t, f); ok || d.state != stateUnconfirmed || !d.subs {
				t.Errorf("marks=%+v complete=%t got %+v", m, ok, d)
			}
		})
	}
}

func TestMultipartUncertainEvidence(t *testing.T) {
	for _, f := range []facts{
		{original: "fr", allFiles: true, track: trackUnknown, spoken: []string{"fr"}},
		{original: "fr", allFiles: true, track: trackUnverifiedRole, spoken: []string{"fr"}, modelForeign: true},
		{original: "fr", allFiles: true, track: track(255), marks: Marks{English: true}},
		{original: "fr", allFiles: true, track: track(255), spoken: []string{"fr"}, modelForeign: true},
		{original: "fr", allFiles: true, modelForeign: true},
		{original: "fr", allFiles: true, modelForeign: true, spoken: []string{""}},
		{original: "fr", allFiles: true, modelForeign: true, spoken: []string{"fr", "und"}},
		{original: "fr", allFiles: true, modelForeign: true, spoken: []string{"fr", "en-US"}},
		{original: "fr", allFiles: true, modelForeign: true, spoken: []string{"fr", "\xff"}},
		{original: "und", allFiles: true, marks: Marks{English: true}},
	} {
		if d := mustQualify(t, f); d.qualifies() || d.state == stateRejected {
			t.Errorf("uncertain evidence %+v gave %+v", f, d)
		}
	}
}
