// Package curation provides operator-tunable admission and catalogue curation
// policies covering foreign-language / English-dub handling and adult, hentai,
// and softcore filtering. Policies persist in PostgreSQL key_values and hot-reload
// in memory without restarting or re-scoring the external classifier.
package curation

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

const (
	// PolicyStoreName is the key_values row identifier storing the active JSON policy.
	PolicyStoreName = "curation_policy_v1"

	// PolicyVersion is the current schema version of Policy.
	PolicyVersion = 1

	// HoldReasonPrefix marks reversible curation holds in processor_publication_holds.
	HoldReasonPrefix = "curation:"

	maxPatternsPerList = 128
	maxPatternLen      = 256
	maxIDsPerList      = 1000
	maxLangCodes       = 32
)

// ForeignPolicy controls how releases mapped to non-allowed original languages
// are handled once catalog metadata is known.
type ForeignPolicy string

const (
	// ForeignPolicyRequireDubEvidence keeps foreign-language works only when the
	// release carries positive English-dub or dual-audio evidence (or an allowlist override).
	ForeignPolicyRequireDubEvidence ForeignPolicy = "require_dub_evidence"
	// ForeignPolicyEnglishOriginalOnly requires original_language to match AllowedOriginalLanguages
	// (or an explicit AllowedTMDBIDs override).
	ForeignPolicyEnglishOriginalOnly ForeignPolicy = "english_original_only"
	// ForeignPolicyAllowAll disables original-language gating (adult/softcore and
	// explicit foreign-dub-group rules still apply if configured).
	ForeignPolicyAllowAll ForeignPolicy = "allow_all"
)

// Policy defines all live-tunable curation controls.
type Policy struct {
	Version int  `json:"version"`
	Enabled bool `json:"enabled"`

	// Foreign-language and English-dub controls.
	ForeignPolicy              ForeignPolicy `json:"foreign_policy"`
	AllowedOriginalLanguages   []string      `json:"allowed_original_languages"`
	AllowSpokenEnglishFallback bool          `json:"allow_spoken_english_fallback"`
	SpokenEnglishMinVotes      int           `json:"spoken_english_min_votes"`
	AllowWesternBareDubbed     bool          `json:"allow_western_bare_dubbed"`
	DubEvidencePatterns        []string      `json:"dub_evidence_patterns"`
	ForeignDubGroupDenylist    []string      `json:"foreign_dub_group_denylist"`
	BlockNonLatinScripts       bool          `json:"block_non_latin_scripts"`
	NonLatinAnimeDubCarveout   bool          `json:"non_latin_anime_dub_carveout"`
	BlockLocalizedForeignTitle bool          `json:"block_localized_foreign_title"`

	// Adult, hentai, and softcore controls.
	RejectTMDBAdult          bool     `json:"reject_tmdb_adult"`
	TMDBExcludeAdultSearch   bool     `json:"tmdb_exclude_adult_search"`
	MaxAdultP                float64  `json:"max_adult_p"`
	LowVoteMaxAdultP         float64  `json:"low_vote_max_adult_p"`
	SoftcoreMaxVoteCount     int      `json:"softcore_max_vote_count"`
	ExplicitAdultPatterns    []string `json:"explicit_adult_patterns"`
	SoftcoreTitlePatterns    []string `json:"softcore_title_patterns"`
	SoftcoreOverviewPatterns []string `json:"softcore_overview_patterns"`

	// Explicit per-title overrides ("movie:18", "tv_show:93405", or bare "18").
	BlockedTMDBIDs []string `json:"blocked_tmdb_ids"`
	AllowedTMDBIDs []string `json:"allowed_tmdb_ids"`

	// Negative-cache TTL (hours) applied to non-English curation rejections.
	NonEnglishNegcacheTTLHours int `json:"non_english_negcache_ttl_hours"`
}

// DefaultPolicy returns the curated, empirically validated default policy that
// admits English originals and foreign works with verified English dubs while
// blocking porn, hentai, softcore erotica, and foreign-audio releases.
func DefaultPolicy() Policy {
	return Policy{
		Version: PolicyVersion,
		Enabled: true,

		ForeignPolicy:              ForeignPolicyRequireDubEvidence,
		AllowedOriginalLanguages:   []string{"en"},
		AllowSpokenEnglishFallback: false,
		SpokenEnglishMinVotes:      500,
		AllowWesternBareDubbed:     true,
		DubEvidencePatterns: []string{
			`\beng(?:lish)?[\s._-]*(?:dub(?:bed)?|audio)\b`,
			`\bengdub\b`,
			`\bdual[\s._-]*audio\b`,
			`\bdualaudio\b`,
			`\bmulti[\s._-]*audio\b`,
			`\[[^\]]*\beng(?:lish)?\b[^\]]*\bdub(?:bed)?\b[^\]]*\]`,
			`\b(?:north[\s._-]*american|us|uk)[\s._-]*dub(?:bed)?\b`,
			`\beng[\s._-]*\+[\s._-]*(?:jap|jpn|kor|chi|fre|fra|spa|ger|deu|ita|rus)\b`,
			`\b(?:jap|jpn|kor|chi|fre|fra|spa|ger|deu|ita|rus)[\s._-]*\+[\s._-]*eng\b`,
			`\b(?:ita|jap|jpn|fre|fra|spa|ger|deu)-(?:jap|jpn|ita|fre|fra|spa|ger|deu)-eng\b`,
			`\beng[\s._-]*(?:ddp?5\.1|dd5\.1|ac3|aac|dts|truehd|atmos)\b`,
		},
		ForeignDubGroupDenylist: []string{
			"megapeer",
			"softbox",
			"omskbird",
			"rutracker",
			"rutor",
			"kinozal",
			"nnmclub",
			"selezen",
			"scarabey",
			"lostfilm",
			"coldfilm",
			"newstudio",
			"baibako",
			"dublado",
			"pldub",
			"lektor",
			"truefrench",
			"vff",
			"vfq",
			"dublaj",
		},
		BlockNonLatinScripts:       true,
		NonLatinAnimeDubCarveout:   true,
		BlockLocalizedForeignTitle: true,

		RejectTMDBAdult:        true,
		TMDBExcludeAdultSearch: true,
		MaxAdultP:              0.55,
		LowVoteMaxAdultP:       0.45,
		SoftcoreMaxVoteCount:   250,
		ExplicitAdultPatterns: []string{
			`\bhentai\b`,
			`\bjavhd\b`,
			`\berotica\b`,
			`\bsoft-?core\b`,
			`\bplayboy[\s._-]*(?:tv|channel|video|mansion|playmate)\b`,
			`\bpenthouse[\s._-]*(?:pet|video|xxx)\b`,
			`\bhustler[\s._-]*(?:video|xxx)\b`,
			`\bvivid[\s._-]*(?:video|entertainment|xxx)\b`,
			`\b(?:brazzers|bangbros|naughtyamerica|realitykings|blacked|vixen|tushy|dorcel|nubilefilms|milfy)\b`,
			`\b(?:private[\s._-]*media|wicked[\s._-]*pictures|evil[\s._-]*angel|digital[\s._-]*playground)\b`,
			`\b(?:umemaro|fakku|nhentai|hanime|pink[\s._-]*pineapple|bunnywalker)\b`,
			`\b(?:pornhub|onlyfans|chaturbate|manyvids|clips4sale|bongacams|camgirl)\b`,
			`\br18\b`,
			`\bdeep[\s._-]+throat\b`,
			`(?:^|[^a-z0-9])18\+(?:[^a-z0-9]|$)`,
		},
		SoftcoreTitlePatterns: []string{
			`\bemmanuelle\b`,
			`\bhotel[\s._-]*erotica\b`,
			`\bco-?ed[\s._-]*confidential\b`,
			`\bsexual[\s._-]*incantations\b`,
			`\berotic[\s._-]*confessions\b`,
			`\bred[\s._-]*shoe[\s._-]*diaries\b`,
			`\btinto[\s._-]*brass\b`,
			`\bla[\s._-]*blue[\s._-]*girl\b`,
			`\bhentai\b`,
			`\bplayboy[\s._-]*tv\b`,
			`\bbarely[\s._-]*legal\b`,
			`\bbikini[\s._-]*summer\b`,
			`\binsatiable[\s._-]*widow\b`,
			`\bnaughty[\s._-]*housewives\b`,
			`\bsex[\s._-]*games[\s._-]*vegas\b`,
			`\bbest[\s._-]*sex[\s._-]*ever\b`,
			`\blove-?hungry[\s._-]*girls\b`,
		},
		SoftcoreOverviewPatterns: []string{
			`\bsoft-?core\b`,
			`\berotic[\s-]*(?:thriller|drama|film|films|movie|movies|anthology|series|comedy|fantasy|fantasies|stories|tales|encounters|adventures)\b`,
			`\bsexually[\s-]*explicit\b`,
			`\bpornographic\b`,
			`\bhardcore[\s-]*(?:porn|sex|adult)\b`,
			`\bnymphomaniac\b`,
			`\blive[\s-]*action[\s-]*hentai\b`,
			`\bhentai\b`,
			`\bskin[\s-]*flick\b`,
			`\bcinemax[\s-]*after[\s-]*dark\b`,
			`\bplayboy[\s-]*tv\b`,
			`\bsexual[\s-]*(?:escapades|fantasies|encounters|adventures)\b`,
		},

		BlockedTMDBIDs: []string{},
		// English-spoken international co-productions whose TMDB original_language is non-en.
		AllowedTMDBIDs: []string{
			"movie:18",     // The Fifth Element (fr)
			"movie:101",    // Leon: The Professional (fr)
			"movie:110415", // Snowpiercer (ko)
			"movie:429",    // The Good, the Bad and the Ugly (it)
			"movie:335",    // Once Upon a Time in the West (it)
		},

		NonEnglishNegcacheTTLHours: 336,
	}
}

// CompiledPolicy holds the validated Policy plus pre-compiled RE2 matchers for
// lock-free hot-path evaluation.
type CompiledPolicy struct {
	Policy Policy

	allowedLangs map[string]struct{}
	blockedIDs   map[string]struct{}
	allowedIDs   map[string]struct{}

	dubPatterns      []*regexp.Regexp
	foreignDubGroups []*regexp.Regexp
	explicitAdult    []*regexp.Regexp
	softcoreTitle    []*regexp.Regexp
	softcoreOverview []*regexp.Regexp
}

// NormalizeAndCompile validates p, normalizes list entries, and pre-compiles all
// RE2 expressions. Any invalid configuration returns a descriptive error.
func NormalizeAndCompile(p Policy) (*CompiledPolicy, error) {
	if p.Version == 0 {
		p.Version = PolicyVersion
	}
	if p.Version != PolicyVersion {
		return nil, fmt.Errorf("curation: unsupported policy version %d (expected %d)", p.Version, PolicyVersion)
	}

	switch p.ForeignPolicy {
	case "":
		p.ForeignPolicy = ForeignPolicyRequireDubEvidence
	case ForeignPolicyRequireDubEvidence, ForeignPolicyEnglishOriginalOnly, ForeignPolicyAllowAll:
	default:
		return nil, fmt.Errorf("curation: invalid foreign_policy %q", p.ForeignPolicy)
	}

	if p.MaxAdultP < 0 || p.MaxAdultP > 1 {
		return nil, fmt.Errorf("curation: max_adult_p must be within [0, 1], got %v", p.MaxAdultP)
	}
	if p.LowVoteMaxAdultP < 0 || p.LowVoteMaxAdultP > 1 {
		return nil, fmt.Errorf("curation: low_vote_max_adult_p must be within [0, 1], got %v", p.LowVoteMaxAdultP)
	}
	if p.SoftcoreMaxVoteCount < 0 || p.SoftcoreMaxVoteCount > 100000 {
		return nil, fmt.Errorf("curation: softcore_max_vote_count must be within [0, 100000], got %d", p.SoftcoreMaxVoteCount)
	}
	if p.SpokenEnglishMinVotes < 0 || p.SpokenEnglishMinVotes > 100000 {
		return nil, fmt.Errorf("curation: spoken_english_min_votes must be within [0, 100000], got %d", p.SpokenEnglishMinVotes)
	}
	if p.NonEnglishNegcacheTTLHours == 0 {
		p.NonEnglishNegcacheTTLHours = 336
	}
	if p.NonEnglishNegcacheTTLHours < 1 || p.NonEnglishNegcacheTTLHours > 8760 {
		return nil, fmt.Errorf("curation: non_english_negcache_ttl_hours must be within [1, 8760], got %d", p.NonEnglishNegcacheTTLHours)
	}

	var err error
	p.AllowedOriginalLanguages, err = normalizeLangCodes(p.AllowedOriginalLanguages)
	if err != nil {
		return nil, err
	}
	if len(p.AllowedOriginalLanguages) == 0 && p.ForeignPolicy != ForeignPolicyAllowAll {
		p.AllowedOriginalLanguages = []string{"en"}
	}

	p.DubEvidencePatterns, err = normalizeList(p.DubEvidencePatterns, "dub_evidence_patterns", maxPatternsPerList, maxPatternLen)
	if err != nil {
		return nil, err
	}
	p.ForeignDubGroupDenylist, err = normalizeLowerList(p.ForeignDubGroupDenylist, "foreign_dub_group_denylist", maxPatternsPerList, 64)
	if err != nil {
		return nil, err
	}
	p.ExplicitAdultPatterns, err = normalizeList(p.ExplicitAdultPatterns, "explicit_adult_patterns", maxPatternsPerList, maxPatternLen)
	if err != nil {
		return nil, err
	}
	p.SoftcoreTitlePatterns, err = normalizeList(p.SoftcoreTitlePatterns, "softcore_title_patterns", maxPatternsPerList, maxPatternLen)
	if err != nil {
		return nil, err
	}
	p.SoftcoreOverviewPatterns, err = normalizeList(p.SoftcoreOverviewPatterns, "softcore_overview_patterns", maxPatternsPerList, maxPatternLen)
	if err != nil {
		return nil, err
	}
	p.BlockedTMDBIDs, err = normalizeTMDBIDList(p.BlockedTMDBIDs, "blocked_tmdb_ids")
	if err != nil {
		return nil, err
	}
	p.AllowedTMDBIDs, err = normalizeTMDBIDList(p.AllowedTMDBIDs, "allowed_tmdb_ids")
	if err != nil {
		return nil, err
	}

	cp := &CompiledPolicy{
		Policy:       p,
		allowedLangs: make(map[string]struct{}, len(p.AllowedOriginalLanguages)),
		blockedIDs:   make(map[string]struct{}, len(p.BlockedTMDBIDs)),
		allowedIDs:   make(map[string]struct{}, len(p.AllowedTMDBIDs)),
	}
	for _, lang := range p.AllowedOriginalLanguages {
		cp.allowedLangs[lang] = struct{}{}
	}
	for _, id := range p.BlockedTMDBIDs {
		cp.blockedIDs[id] = struct{}{}
	}
	for _, id := range p.AllowedTMDBIDs {
		cp.allowedIDs[id] = struct{}{}
	}

	if cp.dubPatterns, err = compileCaseInsensitive(p.DubEvidencePatterns, "dub_evidence_patterns"); err != nil {
		return nil, err
	}
	if cp.foreignDubGroups, err = compileWordTokens(p.ForeignDubGroupDenylist, "foreign_dub_group_denylist"); err != nil {
		return nil, err
	}
	if cp.explicitAdult, err = compileCaseInsensitive(p.ExplicitAdultPatterns, "explicit_adult_patterns"); err != nil {
		return nil, err
	}
	if cp.softcoreTitle, err = compileCaseInsensitive(p.SoftcoreTitlePatterns, "softcore_title_patterns"); err != nil {
		return nil, err
	}
	if cp.softcoreOverview, err = compileCaseInsensitive(p.SoftcoreOverviewPatterns, "softcore_overview_patterns"); err != nil {
		return nil, err
	}

	return cp, nil
}

func normalizeLangCodes(in []string) ([]string, error) {
	if len(in) > maxLangCodes {
		return nil, fmt.Errorf("curation: allowed_original_languages exceeds limit %d", maxLangCodes)
	}
	out := make([]string, 0, len(in))
	for _, raw := range in {
		code := strings.ToLower(strings.TrimSpace(raw))
		if code == "" {
			continue
		}
		if len(code) < 2 || len(code) > 5 {
			return nil, fmt.Errorf("curation: invalid ISO language code %q", raw)
		}
		for _, r := range code {
			if r < 'a' || r > 'z' {
				return nil, fmt.Errorf("curation: invalid ISO language code %q", raw)
			}
		}
		if !slices.Contains(out, code) {
			out = append(out, code)
		}
	}
	return out, nil
}

func normalizeList(in []string, field string, maxItems, maxLen int) ([]string, error) {
	out := make([]string, 0, len(in))
	for _, raw := range in {
		s := strings.TrimSpace(raw)
		if s == "" {
			continue
		}
		if len(s) > maxLen {
			return nil, fmt.Errorf("curation: %s entry exceeds %d characters", field, maxLen)
		}
		if !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	if len(out) > maxItems {
		return nil, fmt.Errorf("curation: %s exceeds maximum %d entries", field, maxItems)
	}
	return out, nil
}

func normalizeLowerList(in []string, field string, maxItems, maxLen int) ([]string, error) {
	out := make([]string, 0, len(in))
	for _, raw := range in {
		s := strings.ToLower(strings.TrimSpace(raw))
		if s == "" {
			continue
		}
		if len(s) > maxLen {
			return nil, fmt.Errorf("curation: %s entry exceeds %d characters", field, maxLen)
		}
		if !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	if len(out) > maxItems {
		return nil, fmt.Errorf("curation: %s exceeds maximum %d entries", field, maxItems)
	}
	return out, nil
}

var tmdbIDSpecRe = regexp.MustCompile(`^(?:(movie|tv_show|tv):)?([0-9]{1,12})$`)

func normalizeTMDBIDList(in []string, field string) ([]string, error) {
	out := make([]string, 0, len(in))
	for _, raw := range in {
		s := strings.ToLower(strings.TrimSpace(raw))
		if s == "" {
			continue
		}
		m := tmdbIDSpecRe.FindStringSubmatch(s)
		if m == nil {
			return nil, fmt.Errorf("curation: %s entry %q must be numeric ID or movie:<id> / tv_show:<id>", field, raw)
		}
		prefix := m[1]
		if prefix == "tv" {
			prefix = "tv_show"
		}
		norm := m[2]
		if prefix != "" {
			norm = prefix + ":" + m[2]
		}
		if !slices.Contains(out, norm) {
			out = append(out, norm)
		}
	}
	if len(out) > maxIDsPerList {
		return nil, fmt.Errorf("curation: %s exceeds maximum %d entries", field, maxIDsPerList)
	}
	return out, nil
}

func compileCaseInsensitive(patterns []string, field string) ([]*regexp.Regexp, error) {
	out := make([]*regexp.Regexp, 0, len(patterns))
	for _, pat := range patterns {
		re, err := regexp.Compile("(?i)" + pat)
		if err != nil {
			return nil, fmt.Errorf("curation: invalid regex in %s (%q): %w", field, pat, err)
		}
		out = append(out, re)
	}
	return out, nil
}

func compileWordTokens(tokens []string, field string) ([]*regexp.Regexp, error) {
	out := make([]*regexp.Regexp, 0, len(tokens))
	for _, tok := range tokens {
		if tok == "" {
			return nil, errors.New("curation: empty token in " + field)
		}
		re, err := regexp.Compile(`(?i)(?:^|[^a-z0-9])` + regexp.QuoteMeta(tok) + `(?:[^a-z0-9]|$)`)
		if err != nil {
			return nil, fmt.Errorf("curation: invalid token in %s (%q): %w", field, tok, err)
		}
		out = append(out, re)
	}
	return out, nil
}
