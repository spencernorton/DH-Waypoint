package curation

import (
	"encoding/json"
	"regexp"
	"strings"
	"unicode"

	"github.com/spencernorton/DH-Waypoint/internal/anime"
	"github.com/spencernorton/DH-Waypoint/internal/classifier/langgate"
	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/spencernorton/DH-Waypoint/internal/negcache"
)

// Decision is the deterministic outcome of evaluating a release against a
// CompiledPolicy.
type Decision struct {
	Allowed       bool
	Reason        string          // stable machine-readable reason code (e.g. "foreign_no_english_dub", "softcore_title")
	NegCache      negcache.Reason // suggested negcache category when !Allowed
	EnglishDub    bool            // true when a non-English original was admitted via English-dub evidence
	MatchedDetail string          // optional diagnostic snippet (never PII)
}

// PostMapInput supplies both release-level and canonical TMDB catalog metadata
// for Stage 2 admission and retroactive preview/sweep evaluation.
type PostMapInput struct {
	ReleaseName      string
	FilePaths        []string
	ParsedTitle      string
	ContentType      model.ContentType
	ContentSource    string
	ContentID        string
	Title            string
	OriginalTitle    string
	OriginalLanguage string
	Adult            bool
	VoteCount        int
	Overview         string
	SpokenLanguages  []string
	AdultP           *float64
}

var (
	// westernBareDubbedRe matches whole-word "DUBBED" (Western Scene/P2P convention
	// such as ".DUBBED.1080p", "[DUBBED]"). Bare ".DUB." is intentionally excluded
	// because Russian/Turkish/French trackers frequently use ".DUB." for non-English dubs.
	westernBareDubbedRe = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])dubbed(?:[^a-z0-9]|$)`)

	// foreignLanguageDubRe detects "<foreign-language> dub/dubbed" so a release like
	// "Hindi Dubbed" or "German Dubbed" never qualifies under AllowWesternBareDubbed.
	foreignLanguageDubRe = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])(hindi|tamil|telugu|kannada|malayalam|bengali|french|german|spanish|castellano|latino|italian|portuguese|russian|ukrainian|polish|arabic|turkish|thai|indonesian|vietnamese|korean|chinese|mandarin|cantonese|japanese|dutch|swedish|norwegian|danish|finnish|czech|hungarian|romanian|greek|hebrew|persian|farsi|urdu|dublado|lektor|truefrench|vff|vfq|dublaj)[\s._-]{0,3}dub(?:bed)?s?(?:[^a-z0-9]|$)`)

	// explicitXXXTagRe catches standalone XXX adult release tags while sparing the
	// mainstream Vin Diesel "xXx" action film franchise titles.
	explicitXXXTagRe = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])xxx(?:[^a-z0-9]|$)`)
	xxxMovieTitleRe  = regexp.MustCompile(`(?i)(?:^|[\s._\-\[\(])xxx[\s._-]+(?:2002|2005|2017|state[\s._-]*of[\s._-]*the[\s._-]*union|return[\s._-]*of[\s._-]*xander[\s._-]*cage|trilogy|collection)\b`)
)

// ParseAdultPFromTrace extracts neural_heads.adult_p from an external processor's
// trace JSON if present.
func ParseAdultPFromTrace(trace json.RawMessage) *float64 {
	if len(trace) == 0 {
		return nil
	}
	var parsed struct {
		NeuralHeads struct {
			AdultP *float64 `json:"adult_p"`
		} `json:"neural_heads"`
	}
	if err := json.Unmarshal(trace, &parsed); err != nil {
		return nil
	}
	return parsed.NeuralHeads.AdultP
}

// ContainsNonLatinScript reports whether s contains a character from a non-Latin
// script that strongly signals non-English content (Cyrillic, Han, Hiragana,
// Katakana, Hangul, Arabic, Hebrew, Devanagari, Bengali, Tamil, Thai). Accented
// Latin letters and Greek symbols are deliberately excluded.
func ContainsNonLatinScript(s string) bool {
	for _, r := range s {
		switch {
		case unicode.Is(unicode.Cyrillic, r),
			unicode.Is(unicode.Han, r),
			unicode.Is(unicode.Hiragana, r),
			unicode.Is(unicode.Katakana, r),
			unicode.Is(unicode.Hangul, r),
			unicode.Is(unicode.Arabic, r),
			unicode.Is(unicode.Hebrew, r),
			unicode.Is(unicode.Devanagari, r),
			unicode.Is(unicode.Bengali, r),
			unicode.Is(unicode.Tamil, r),
			unicode.Is(unicode.Thai, r):
			return true
		}
	}
	return false
}

// HasEnglishDubEvidence reports whether the release name (or its media file paths)
// carries positive evidence of an English dub or English-inclusive dual-audio track,
// without being disqualified by a foreign-dub group or foreign-language dub label.
func (cp *CompiledPolicy) HasEnglishDubEvidence(releaseName string, filePaths []string) bool {
	if cp == nil {
		return false
	}
	if cp.matchesForeignDubGroup(releaseName) {
		return false
	}
	for _, fp := range filePaths {
		if cp.matchesForeignDubGroup(fp) {
			return false
		}
	}

	checkText := func(s string) bool {
		if s == "" {
			return false
		}
		for _, re := range cp.dubPatterns {
			if re.MatchString(s) {
				return true
			}
		}
		if cp.Policy.AllowWesternBareDubbed && westernBareDubbedRe.MatchString(s) {
			if !foreignLanguageDubRe.MatchString(s) && !anime.ForeignAudioOnly(s) {
				return true
			}
		}
		return false
	}

	if checkText(releaseName) {
		return true
	}
	for _, fp := range filePaths {
		if checkText(fp) {
			return true
		}
	}
	return false
}

// EvaluatePreMapAdultOnly performs zero-I/O explicit adult/hentai filtering for
// non-video media families (book, game_rom, game_pc) without applying
// video-specific foreign-dub or anime audio heuristics.
func (cp *CompiledPolicy) EvaluatePreMapAdultOnly(releaseName string, filePaths []string) Decision {
	if cp == nil || !cp.Policy.Enabled {
		return Decision{Allowed: true}
	}
	if pat, ok := cp.matchesExplicitAdult(releaseName, filePaths); ok {
		return Decision{
			Allowed:       false,
			Reason:        "explicit_adult_pattern",
			NegCache:      negcache.ReasonAdult,
			MatchedDetail: pat,
		}
	}
	return Decision{Allowed: true}
}

// EvaluatePreMap performs zero-I/O curation checks in Stage 0 before calling
// external processors or TMDB.
func (cp *CompiledPolicy) EvaluatePreMap(releaseName string, filePaths []string) Decision {
	if cp == nil || !cp.Policy.Enabled {
		return Decision{Allowed: true}
	}

	if pat, ok := cp.matchesExplicitAdult(releaseName, filePaths); ok {
		return Decision{
			Allowed:       false,
			Reason:        "explicit_adult_pattern",
			NegCache:      negcache.ReasonAdult,
			MatchedDetail: pat,
		}
	}

	if cp.matchesForeignDubGroup(releaseName) {
		return Decision{
			Allowed:  false,
			Reason:   "foreign_dub_group",
			NegCache: negcache.ReasonNonEnglish,
		}
	}
	for _, fp := range filePaths {
		if cp.matchesForeignDubGroup(fp) {
			return Decision{
				Allowed:  false,
				Reason:   "foreign_dub_group",
				NegCache: negcache.ReasonNonEnglish,
			}
		}
	}

	if anime.ForeignAudioOnly(releaseName) {
		return Decision{
			Allowed:  false,
			Reason:   "foreign_audio_marker",
			NegCache: negcache.ReasonNonEnglish,
		}
	}

	if cp.Policy.BlockNonLatinScripts && ContainsNonLatinScript(releaseName) {
		if !(cp.Policy.NonLatinAnimeDubCarveout && cp.HasEnglishDubEvidence(releaseName, filePaths)) {
			return Decision{
				Allowed:  false,
				Reason:   "non_latin_script",
				NegCache: negcache.ReasonNamePolicy,
			}
		}
	}

	return Decision{Allowed: true}
}

// EvaluateStage1Adult applies the global Armiger adult_p ceiling immediately
// after Stage 1 classification.
func (cp *CompiledPolicy) EvaluateStage1Adult(adultP *float64) Decision {
	if cp == nil || !cp.Policy.Enabled {
		return Decision{Allowed: true}
	}
	if cp.Policy.MaxAdultP > 0 && adultP != nil && *adultP >= cp.Policy.MaxAdultP {
		return Decision{
			Allowed:  false,
			Reason:   "adult_probability_threshold",
			NegCache: negcache.ReasonAdult,
		}
	}
	return Decision{Allowed: true}
}

// EvaluatePostMap evaluates the full curation policy using both release metadata
// and resolved canonical TMDB content metadata. Used identically by Stage 2 live
// admission and the Preview / Retroactive Sweep APIs.
func (cp *CompiledPolicy) EvaluatePostMap(in PostMapInput) Decision {
	if cp == nil || !cp.Policy.Enabled {
		return Decision{Allowed: true}
	}

	// 1. Explicit per-title blocklist always wins.
	if cp.matchesIDSet(cp.blockedIDs, in.ContentType, in.ContentID) {
		return Decision{
			Allowed:  false,
			Reason:   "blocked_tmdb_id",
			NegCache: negcache.ReasonScopeExcluded,
		}
	}

	// 2. TMDB adult flag or XXX content type.
	if cp.Policy.RejectTMDBAdult && (in.Adult || in.ContentType == model.ContentTypeXxx) {
		return Decision{
			Allowed:  false,
			Reason:   "tmdb_adult",
			NegCache: negcache.ReasonAdult,
		}
	}

	// 3. Global adult_p ceiling.
	if d := cp.EvaluateStage1Adult(in.AdultP); !d.Allowed {
		return d
	}

	// 4. Explicit adult / hentai / studio patterns on release name or file paths.
	//    When a high-vote mainstream title (e.g. "xXx") is matched, skip generic
	//    XXX tag collisions while still blocking unambiguous adult studio/hentai tokens.
	if pat, ok := cp.matchesExplicitAdultPostMap(in); ok {
		return Decision{
			Allowed:       false,
			Reason:        "explicit_adult_pattern",
			NegCache:      negcache.ReasonAdult,
			MatchedDetail: pat,
		}
	}

	isAllowedOverride := cp.matchesIDSet(cp.allowedIDs, in.ContentType, in.ContentID)

	// 5. Softcore title, low-vote overview, and low-vote adult_p rules
	//    (explicit AllowedTMDBIDs override bypasses heuristic softcore checks).
	if !isAllowedOverride {
		if pat, ok := matchAny(cp.softcoreTitle, in.Title, in.OriginalTitle); ok {
			return Decision{
				Allowed:       false,
				Reason:        "softcore_title",
				NegCache:      negcache.ReasonAdult,
				MatchedDetail: pat,
			}
		}
		if in.VoteCount <= cp.Policy.SoftcoreMaxVoteCount {
			if pat, ok := matchAny(cp.softcoreOverview, in.Overview); ok {
				return Decision{
					Allowed:       false,
					Reason:        "softcore_overview",
					NegCache:      negcache.ReasonAdult,
					MatchedDetail: pat,
				}
			}
			if cp.Policy.LowVoteMaxAdultP > 0 && in.AdultP != nil && *in.AdultP >= cp.Policy.LowVoteMaxAdultP {
				return Decision{
					Allowed:  false,
					Reason:   "low_vote_adult_probability",
					NegCache: negcache.ReasonAdult,
				}
			}
		}
	}

	// 6. Foreign-dub groups, foreign-audio markers, non-Latin scripts, and
	//    foreign-localized editions of English works (always enforced, even on
	//    English originals or AllowedTMDBIDs, so Russian/Polish dubs of Hollywood
	//    movies are never admitted).
	if cp.matchesForeignDubGroup(in.ReleaseName) {
		return Decision{
			Allowed:  false,
			Reason:   "foreign_dub_group",
			NegCache: negcache.ReasonNonEnglish,
		}
	}
	for _, fp := range in.FilePaths {
		if cp.matchesForeignDubGroup(fp) {
			return Decision{
				Allowed:  false,
				Reason:   "foreign_dub_group",
				NegCache: negcache.ReasonNonEnglish,
			}
		}
	}
	if anime.ForeignAudioOnly(in.ReleaseName) {
		return Decision{
			Allowed:  false,
			Reason:   "foreign_audio_marker",
			NegCache: negcache.ReasonNonEnglish,
		}
	}
	if cp.Policy.BlockNonLatinScripts && ContainsNonLatinScript(in.ReleaseName) {
		if !(cp.Policy.NonLatinAnimeDubCarveout && cp.HasEnglishDubEvidence(in.ReleaseName, in.FilePaths)) {
			return Decision{
				Allowed:  false,
				Reason:   "non_latin_script",
				NegCache: negcache.ReasonNamePolicy,
			}
		}
	}
	if cp.Policy.BlockLocalizedForeignTitle && in.ParsedTitle != "" &&
		langgate.LocalizedTitle(in.ParsedTitle, in.Title, in.OriginalTitle, in.OriginalLanguage) {
		return Decision{
			Allowed:  false,
			Reason:   "localized_foreign_title",
			NegCache: negcache.ReasonNonEnglish,
		}
	}

	// 7. Original-language vs English-dub policy.
	if cp.Policy.ForeignPolicy == ForeignPolicyAllowAll {
		return Decision{Allowed: true}
	}

	origLang := strings.ToLower(strings.TrimSpace(in.OriginalLanguage))
	if origLang == "" {
		// Missing TMDB original_language metadata: allow ASCII/Latin titles that
		// passed every foreign-audio and adult check above.
		return Decision{Allowed: true}
	}
	if _, ok := cp.allowedLangs[origLang]; ok {
		return Decision{Allowed: true}
	}
	if isAllowedOverride {
		return Decision{Allowed: true}
	}
	if cp.Policy.AllowSpokenEnglishFallback && in.VoteCount >= cp.Policy.SpokenEnglishMinVotes {
		for _, sl := range in.SpokenLanguages {
			if strings.EqualFold(strings.TrimSpace(sl), "en") {
				return Decision{Allowed: true}
			}
		}
	}

	switch cp.Policy.ForeignPolicy {
	case ForeignPolicyEnglishOriginalOnly:
		return Decision{
			Allowed:  false,
			Reason:   "foreign_original_language",
			NegCache: negcache.ReasonNonEnglish,
		}
	case ForeignPolicyRequireDubEvidence:
		if cp.HasEnglishDubEvidence(in.ReleaseName, in.FilePaths) {
			return Decision{
				Allowed:    true,
				EnglishDub: true,
			}
		}
		return Decision{
			Allowed:  false,
			Reason:   "foreign_no_english_dub",
			NegCache: negcache.ReasonNonEnglish,
		}
	default:
		return Decision{Allowed: true}
	}
}

func (cp *CompiledPolicy) matchesIDSet(set map[string]struct{}, ct model.ContentType, id string) bool {
	id = strings.TrimSpace(id)
	if id == "" || len(set) == 0 {
		return false
	}
	if _, ok := set[id]; ok {
		return true
	}
	if ct != "" {
		if _, ok := set[strings.ToLower(string(ct))+":"+id]; ok {
			return true
		}
	}
	return false
}

func (cp *CompiledPolicy) matchesForeignDubGroup(s string) bool {
	if s == "" {
		return false
	}
	for _, re := range cp.foreignDubGroups {
		if re.MatchString(s) {
			return true
		}
	}
	return false
}

func (cp *CompiledPolicy) matchesExplicitAdult(releaseName string, filePaths []string) (string, bool) {
	check := func(s string) (string, bool) {
		if s == "" {
			return "", false
		}
		if explicitXXXTagRe.MatchString(s) && !xxxMovieTitleRe.MatchString(s) {
			return "xxx", true
		}
		for _, re := range cp.explicitAdult {
			if re.MatchString(s) {
				return re.String(), true
			}
		}
		return "", false
	}
	if pat, ok := check(releaseName); ok {
		return pat, true
	}
	for _, fp := range filePaths {
		if pat, ok := check(fp); ok {
			return pat, true
		}
	}
	return "", false
}

func (cp *CompiledPolicy) matchesExplicitAdultPostMap(in PostMapInput) (string, bool) {
	isMainstreamXXX := strings.EqualFold(strings.TrimSpace(in.Title), "xxx") ||
		strings.HasPrefix(strings.ToLower(strings.TrimSpace(in.Title)), "xxx:")
	check := func(s string) (string, bool) {
		if s == "" {
			return "", false
		}
		if !isMainstreamXXX && explicitXXXTagRe.MatchString(s) && !xxxMovieTitleRe.MatchString(s) {
			return "xxx", true
		}
		for _, re := range cp.explicitAdult {
			if re.MatchString(s) {
				return re.String(), true
			}
		}
		return "", false
	}
	if pat, ok := check(in.ReleaseName); ok {
		return pat, true
	}
	for _, fp := range in.FilePaths {
		if pat, ok := check(fp); ok {
			return pat, true
		}
	}
	return "", false
}

func matchAny(res []*regexp.Regexp, values ...string) (string, bool) {
	for _, v := range values {
		if v == "" {
			continue
		}
		for _, re := range res {
			if re.MatchString(v) {
				return re.String(), true
			}
		}
	}
	return "", false
}
