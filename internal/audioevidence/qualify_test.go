//go:build cataloglab

package audioevidence

import (
	"math"
	"testing"
)

func score(v float64) *float64 { return &v }

func mustQualify(t *testing.T, f facts) decision {
	t.Helper()

	d, err := qualify(f)
	if err != nil {
		t.Fatalf("qualify(%+v): %v", f, err)
	}

	return d
}

func TestQualify(t *testing.T) {
	reviewed := func(f facts) facts {
		f.legacyLikely, f.identityVerified, f.sourceVerified, f.holdReviewed = true, true, true, true
		return f
	}

	for name, tc := range map[string]struct {
		facts  facts
		state  state
		reason string
	}{
		"nothing known":              {facts{}, stateUnconfirmed, "verify_original"},
		"foreign without evidence":   {facts{original: "fr", allFiles: true}, stateUnconfirmed, "insufficient_evidence"},
		"measured main":              {facts{original: "fr", track: trackEnglishMain}, stateConfirmed, "measured_english"},
		"measured other":             {facts{original: "fr", track: trackEnglishOther}, stateConfirmed, "measured_english"},
		"measured, unknown work":     {facts{track: trackEnglishMain}, stateConfirmed, "measured_english"},
		"measured beats marks":       {facts{original: "ja", marks: marks(eng | dub), track: trackNotEnglish}, stateRejected, "measured_absent"},
		"English mark":               {facts{original: "ja", marks: marks(eng), allFiles: true}, stateConfirmed, "release_mark"},
		"dual mark":                  {facts{original: "ja", marks: marks(dual), allFiles: true}, stateConfirmed, "release_mark"},
		"dub mark":                   {facts{original: "ja", marks: marks(dub), allFiles: true}, stateConfirmed, "release_mark"},
		"mark, incomplete files":     {facts{original: "ja", marks: marks(eng | dub)}, stateUnconfirmed, "files_incomplete"},
		"generic, incomplete files":  {facts{original: "ja", marks: marks(dual), gateEnglish: true}, stateUnconfirmed, "files_incomplete"},
		"measured, incomplete files": {facts{original: "ja", marks: marks(eng), track: trackEnglishOther}, stateConfirmed, "measured_english"},
		"English, incomplete files":  {facts{original: "en", score: score(0.5)}, stateConfirmed, "english_original"},
		"English beside other dub":   {facts{original: "ja", marks: marks(eng | other), allFiles: true}, stateConfirmed, "release_mark"},
		"generic beside other dub":   {facts{original: "ja", marks: marks(dual | dub | other), allFiles: true}, stateUnconfirmed, "insufficient_evidence"},
		"subtitles only":             {facts{original: "ja", marks: marks(subs), measuredSubs: true, allFiles: true}, stateUnconfirmed, "insufficient_evidence"},
		"existing gate only":         {facts{original: "ja", gateEnglish: true}, stateLikely, "metadata_only"},
		"spoken English only":        {facts{original: "ja", spoken: []string{"ja", "en"}, modelForeign: true}, stateLikely, "metadata_only"},
		"model and spoken foreign":   {facts{original: "ja", spoken: []string{"ja"}, modelForeign: true, allFiles: true}, stateRejected, "model_and_spoken_foreign"},
		"model without spoken":       {facts{original: "ja", modelForeign: true}, stateUnconfirmed, "insufficient_evidence"},
		"wrong work":                 {facts{original: "ja", marks: marks(eng), track: trackEnglishMain, wrongIdentity: true}, stateUnconfirmed, "verify_work"},
		"cutoff":                     {facts{original: "en", score: score(0.20)}, stateConfirmed, "english_original"},
		"just below the cutoff":      {facts{original: "en", score: score(math.Nextafter(0.20, 0))}, stateRejected, "below_cutoff"},
		"zero is a score":            {facts{original: "en", score: score(0), marks: marks(eng)}, stateRejected, "below_cutoff"},
		"missing score":              {facts{original: "en", marks: marks(eng | dub), track: trackEnglishMain, gateEnglish: true}, stateUndecided, "score_missing"},
		"likely, unmeasured":         {reviewed(facts{original: "ja", marks: marks(eng)}), stateLikely, "measurement_required"},
		"likely, measured foreign":   {reviewed(facts{original: "ja", track: trackNotEnglish}), stateRejected, "measured_absent"},
		"likely, lifted":             {reviewed(facts{original: "ja", track: trackEnglishOther}), stateConfirmed, "measured_english"},
		"likely, English, no score":  {reviewed(facts{original: "en", track: trackEnglishMain}), stateUndecided, "score_missing"},
		"likely, not reviewed":       {facts{original: "ja", legacyLikely: true, track: trackEnglishMain}, stateLikely, "review_required"},
		"other hold":                 {facts{original: "ja", track: trackEnglishMain, otherHold: true}, stateUndecided, "other_hold"},
	} {
		if got := mustQualify(t, tc.facts); got.state != tc.state || got.reason != tc.reason {
			t.Errorf("%s: got %d %q, want %d %q", name, got.state, got.reason, tc.state, tc.reason)
		}
	}

	for _, v := range []float64{-0.01, 1.01, math.NaN(), math.Inf(1), math.Inf(-1)} {
		if d, err := qualify(facts{original: "en", score: &v}); err == nil || d.qualifies() {
			t.Errorf("score %v: %+v, %v", v, d, err)
		}
	}

	for _, code := range []string{"", "EN", "eng", "en-US", "xx", "und", "zxx", "mul", "mis", "j", "jpan", "j1", "日本"} {
		if d := mustQualify(t, facts{original: code, marks: marks(eng)}); d.qualifies() {
			t.Errorf("original %q with a mark: %+v", code, d)
		}
	}
}

// TestQualifyProperties checks the rules over every combination of the inputs
// instead of repeating the order of the code.
func TestQualifyProperties(t *testing.T) {
	scores := []*float64{nil, score(0), score(0.19), score(0.20), score(1)}

	for _, original := range []string{"en", "ja", "und", ""} {
		for _, tr := range []track{trackUnknown, trackEnglishMain, trackEnglishOther, trackNotEnglish} {
			for i, sc := range scores {
				if original != "en" && i > 1 {
					break // the score matters for English originals only
				}

				for m := range 1 << 5 {
					if m&subs != 0 {
						continue // checkProperties flips the subtitle marks
					}

					for b := range 1 << 9 {
						bit := func(i int) bool { return b&(1<<i) != 0 }
						f := facts{
							original: original, marks: marks(m), track: tr, score: sc,
							allFiles: bit(0), modelForeign: bit(1), legacyLikely: bit(2),
							identityVerified: bit(3), sourceVerified: bit(4), holdReviewed: bit(5),
							wrongIdentity: bit(6), otherHold: bit(7), gateEnglish: bit(8),
						}
						checkProperties(t, f)

						if t.Failed() {
							return
						}
					}
				}
			}
		}
	}
}

func checkProperties(t *testing.T, f facts) {
	t.Helper()

	d := mustQualify(t, f)
	fail := func(rule string) { t.Errorf("%s: %+v gives %+v", rule, f, d) }
	measured := f.track == trackEnglishMain || f.track == trackEnglishOther

	if d.subs != (f.measuredSubs || f.marks.EnglishSubtitles) {
		fail("subtitles are reported as they are")
	}

	if f.original == "en" && f.score == nil && (d.qualifies() || d.state == stateRejected && !f.legacyLikely) {
		fail("no decision without a score")
	}

	if d.qualifies() {
		switch {
		case f.otherHold || f.wrongIdentity:
			fail("a hold or a wrong work never qualifies")
		case f.legacyLikely && !(measured && f.identityVerified && f.sourceVerified && f.holdReviewed):
			fail("a likely hold needs a measured track and every review")
		case f.original == "en" && *f.score < 0.20:
			fail("the cutoff is strict")
		case f.original != "en" && !measured &&
			!f.marks.English && (f.marks.NonEnglishDub || !f.marks.DualAudio && !f.marks.Dub):
			fail("a foreign work needs a track or a clear mark")
		case f.original != "en" && !measured && !f.allFiles:
			fail("marks need the complete file list")
		case f.original != "en" && f.track == trackNotEnglish:
			fail("a measured foreign track wins")
		}
	}

	// Metadata and subtitles never change whether a release qualifies.
	g := f
	g.gateEnglish, g.modelForeign, g.spoken = !f.gateEnglish, !f.modelForeign, []string{"en"}
	g.measuredSubs, g.marks.EnglishSubtitles = !f.measuredSubs, !f.marks.EnglishSubtitles

	if mustQualify(t, g).qualifies() != d.qualifies() {
		fail("metadata or subtitles changed the result")
	}
}

// TestMarksOfForeignOriginals takes releases of a foreign work from their text
// to the decision. Each of the first group was once confirmed by mistake.
func TestMarksOfForeignOriginals(t *testing.T) {
	const q = "Quiet Harbor 1080p "

	for _, tc := range []struct {
		name  string
		files []string
		want  bool
	}{
		{q + "Hindi ORG Dual Audio", nil, false},
		{q + "Dubbed [Hindi ORG]", nil, false},
		{q + "Dubbed", []string{"Hindi/05.mkv"}, false},
		{q + "Dual Audio [Hindi + Tamil] [ENG]", nil, false},
		{q, []string{"Trailer (English).mkv"}, false},
		{q, []string{"Sample [ENG].mkv"}, false},
		{q + "Japanese Audio ENG x264 Multi Subs", nil, false},
		{q + "Dual Audio (No English Track)", nil, false},
		{q + "[No English Audio]\a", []string{"05 [English Dub].mkv"}, false},
		{q, []string{"p01 English Dub.mkv", "p02 Japanese Audio.mkv"}, false},
		{"Quiet.Harbor.1080p.No.English.Audio.Eng.Sub", []string{"05 [English Dub].mkv"}, false},

		{q + "Dual Audio", []string{"05.mkv"}, true},
		{q + "Dubbed", []string{"05.mkv"}, true},
		{q + "English Dub", []string{"05.mkv"}, true},
		{"Quiet.Harbor.1080p.Dual.Audio.Eng.Sub", []string{"05.mkv"}, true},
	} {
		f := facts{original: "ja", marks: Read(tc.name, tc.files), allFiles: true}
		if d := mustQualify(t, f); d.qualifies() != tc.want || d.state == stateRejected {
			t.Errorf("%q with %q: %+v from %+v", tc.name, tc.files, d, f.marks)
		}

		// A measured English track decides without the marks.
		f.track = trackEnglishOther
		if !mustQualify(t, f).qualifies() {
			t.Errorf("%q with %q: the measured track was ignored", tc.name, tc.files)
		}
	}
}
