//go:build cataloglab

package audioevidence

import (
	"errors"
	"regexp"
	"slices"
	"strings"
)

// This file is an offline evaluator for shadow comparisons. It is pure, has no
// caller outside the package's tests and decides nothing in a normal build.

// englishCutoff is the score below which an English original is rejected. A
// score equal to the cutoff is kept.
const englishCutoff = 0.20

var errScore = errors.New("audioevidence: English score is not between 0 and 1")

// track is the result of measuring the audio tracks of a release. The zero
// value covers every track that was not read or not read with certainty.
type track uint8

const (
	trackUnknown track = iota
	trackEnglishMain
	trackEnglishOther // verified spoken alternate, commentary excluded
	trackNotEnglish
	// A language tag without a programme role cannot prove spoken English.
	trackUnverifiedRole
	// All English streams are known commentary. A name cannot overrule this.
	trackEnglishCommentaryOnly
)

func (t track) english() bool { return t == trackEnglishMain || t == trackEnglishOther }

type state uint8

const (
	stateUndecided   state = iota // no decision: an existing one stays as it is
	stateConfirmed                // English audio is proven, or the work is English
	stateLikely                   // hints without proof; stays hidden
	stateUnconfirmed              // no proof
	stateRejected                 // foreign, or an English original under the cutoff
)

// facts is what is known about one release.
type facts struct {
	original string // lower-case code of the work's original language
	marks    Marks
	// allFiles says that marks were read from the complete file list. Read gives
	// no marks for a list over its limits.
	allFiles bool

	track        track
	measuredSubs bool // an English subtitle track was measured

	score *float64 // English score of an English original; nil when missing

	// legacyLikely is an earlier "likely English" hold. Only a measured English
	// track together with all three reviews of this release lifts it.
	legacyLikely     bool
	identityVerified bool
	sourceVerified   bool
	holdReviewed     bool

	wrongIdentity bool // the release may belong to another work
	otherHold     bool // any other hold; never lifted here

	// Metadata of the work and older decisions. They never prove audio.
	gateEnglish  bool     // the existing gate calls the release English
	modelForeign bool     // the model calls the release foreign
	spoken       []string // spoken languages of the work
}

type decision struct {
	state  state
	reason string
	subs   bool // English subtitles, measured or marked; independent of state
}

func (d decision) qualifies() bool { return d.state == stateConfirmed }

// qualify judges one release. The only error is an invalid score.
func qualify(f facts) (decision, error) {
	if f.score != nil && !(*f.score >= 0 && *f.score <= 1) { // also rejects NaN
		return decision{}, errScore
	}

	s, reason := judge(f)

	return decision{state: s, reason: reason, subs: f.measuredSubs || f.marks.EnglishSubtitles}, nil
}

func judge(f facts) (state, string) {
	if f.otherHold {
		return stateUndecided, "other_hold"
	}

	if f.wrongIdentity {
		return stateUnconfirmed, "verify_work"
	}
	if f.original != "en" && !foreignCode(f.original) && !f.track.english() {
		return stateUnconfirmed, "verify_original"
	}

	if f.legacyLikely {
		switch {
		case f.track == trackEnglishCommentaryOnly:
			return stateUnconfirmed, "commentary_only"
		case f.track == trackNotEnglish && foreignCode(f.original) && f.identityVerified:
			return stateRejected, "measured_absent"
		case !f.track.english():
			return stateLikely, "measurement_required"
		case !f.identityVerified || !f.sourceVerified || !f.holdReviewed:
			return stateLikely, "review_required"
		}
	}

	if f.original == "en" {
		switch {
		case f.score == nil:
			return stateUndecided, "score_missing"
		case *f.score < englishCutoff:
			return stateRejected, "below_cutoff"
		}

		return stateConfirmed, "english_original"
	}

	switch {
	case f.track.english():
		return stateConfirmed, "measured_english"
	case f.track == trackEnglishCommentaryOnly:
		return stateUnconfirmed, "commentary_only"
	case f.track == trackNotEnglish:
		return stateRejected, "measured_absent"
	case !foreignCode(f.original):
		return stateUnconfirmed, "verify_original"
	case f.track > trackEnglishCommentaryOnly:
		// An invalid measurement is not the same as an absent measurement.
		return stateUnconfirmed, "insufficient_evidence"
	case proves(f.marks) && !f.allFiles:
		// An unread file may contradict or confine the mark.
		return stateUnconfirmed, "files_incomplete"
	case proves(f.marks):
		return stateConfirmed, "release_mark"
	case f.track == trackUnverifiedRole:
		return stateUnconfirmed, "track_role_unknown"
	case f.gateEnglish || slices.Contains(f.spoken, "en"):
		return stateLikely, "metadata_only"
	case !f.allFiles && f.modelForeign && len(f.spoken) > 0:
		return stateUnconfirmed, "files_incomplete"
	case f.modelForeign && len(f.spoken) > 0:
		for _, code := range f.spoken {
			if !foreignCode(code) {
				return stateUnconfirmed, "insufficient_evidence"
			}
		}
		return stateRejected, "model_and_spoken_foreign"
	}

	return stateUnconfirmed, "insufficient_evidence"
}

// proves reports whether the marks alone establish English audio. A dub for
// another language contradicts a generic mark, not an explicit English one.
func proves(m Marks) bool {
	return m.English || !m.NonEnglishDub && (m.DualAudio || m.Dub)
}

// foreignCode reports whether code names one known language other than English.
func foreignCode(code string) bool {
	switch code {
	case "en", "eng", "xx", "und", "zxx", "mul", "mis":
		return false
	}

	if len(code) != 2 && len(code) != 3 {
		return false
	}

	for _, c := range []byte(code) {
		if c < 'a' || c > 'z' {
			return false
		}
	}

	return true
}

// Some releases give a mark to one episode or an excerpt. Neither that
// part nor an incomplete input establishes either language for the pack.
func observeRelease(name string, paths []string, complete bool) (Marks, bool) {
	if !readable(name, paths) {
		return Marks{}, false
	}
	r, named := scanRelease(name, paths)
	m := r.all.marks()
	if r.all.conflict {
		return m, false
	}
	if !proves(m) {
		return m, complete
	}
	unclear := func() (Marks, bool) {
		m.English = false
		m.DualAudio = false
		m.Dub = false
		return m, false
	}
	// Even a single video may sit beside a track for a different episode.
	// Only a release-wide mark or a compatible English audio track can cover
	// an otherwise unmarked video.
	videos := 0
	var singleVideoKey string
	for k, v := range r.versions {
		if v&isVideo != 0 {
			videos++
			singleVideoKey = k
		}
	}
	singleCovered := false
	if videos == 1 {
		vWords := strings.Fields(singleVideoKey)
		for tk, tv := range r.versions {
			if tv&isEnglishTrack == 0 {
				continue
			}
			compatible := true
			for _, w := range strings.Fields(tk) {
				if !slices.Contains(vWords, w) {
					compatible = false
					break
				}
			}
			if compatible {
				singleCovered = true
				break
			}
		}
	}
	for _, v := range r.versions {
		if v&isVideo == 0 || v&isEnglish != 0 {
			continue
		}
		if v&(isForeign|isSubbed) != 0 {
			return unclear()
		}
		if !named && !singleCovered {
			return unclear()
		}
	}
	if contradicts(name, m) || slices.ContainsFunc(paths, func(p string) bool { return contradicts(p, m) }) {
		return unclear()
	}
	return m, complete
}

// Match qualified refusals and hard-coded subtitle tags even when an
// intervening word separates the language from its negative qualifier.
var refusalScope = regexp.MustCompile(`(?i)\b(?:no|without|missing|partial(?:ly)?|half)[. _:/+()-]+(?:[a-z]+[. _:/+()-]+){0,2}(?:english|eng)[. _:/+()-]+(?:track|dub(?:bed)?|audio|voice)\b|\b(?:hc|hardsub(?:bed)?)[. _:/+()-]+(?:english|eng)\b|\b(?:english|eng)[. _:/+()-]+(?:hc|hardsub(?:bed)?)\b|\b(?:dual[ ._-]+audio|english[. _-]+dub(?:bed)?)\s*\(\s*(?:ep(?:isode)?\.?[ ._-]*|e)[0-9]+|\b(?:english|eng)[ ._-]+dub(?:bed)?[ ._-]+[0-9]+/[0-9]+\b`)
var refusalLetters = strings.NewReplacer("о", "o", "О", "O", "ο", "o", "Ο", "O")

func contradicts(s string, m Marks) bool {
	if refusalScope.MatchString(refusalLetters.Replace(s)) {
		return true
	}
	// Leading language brackets can qualify a generic dub just as trailing
	// brackets can. They never disprove an explicit English audio label.
	if m.English {
		return false
	}
	for _, text := range strings.FieldsFunc(s, func(c rune) bool { return c == '/' || c == '\\' }) {
		for _, tok := range scan(text) {
			if !tok.bracket {
				break
			}
			if code, ok := languages[tok.text]; ok && code != english_ {
				return true
			}
		}
	}
	return false
}
