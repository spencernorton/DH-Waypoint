package torznab

import "strings"

type Profile struct {
	ID                      string `validate:"required"`
	Title                   string
	DisableOrderByRelevance bool
	DefaultLimit            uint
	MaxLimit                uint
	Tags                    []string
	LeanProfile             string `yaml:"lean_profile"`
	LeanUnlinkedPolicy      string `yaml:"lean_unlinked_policy"`
	LeanNonVideoPolicy      string `yaml:"lean_non_video_policy"`
}

var ProfileDefault = Profile{
	ID:           "default",
	Title:        "DH-Waypoint",
	DefaultLimit: 100,
	MaxLimit:     100,
}

func (p Profile) MergeDefaults() Profile {
	if p.Title == "" {
		p.Title = ProfileDefault.Title
	}

	if p.DefaultLimit == 0 {
		p.DefaultLimit = ProfileDefault.DefaultLimit
	}

	if p.MaxLimit == 0 {
		p.MaxLimit = ProfileDefault.MaxLimit
	}

	if p.DefaultLimit > p.MaxLimit {
		p.DefaultLimit = p.MaxLimit
	}

	return p
}

func (p Profile) Caps() Caps {
	return Caps{
		Server: CapsServer{
			Title: p.Title,
		},
		Limits: CapsLimits{
			Max:     p.MaxLimit,
			Default: p.DefaultLimit,
		},
		Searching: CapsSearching{
			Search: CapsSearch{
				Available: "yes",
				SupportedParams: strings.Join([]string{
					ParamQuery,
					ParamIMDBID,
					ParamTMDBID,
				}, ","),
			},
			TvSearch: CapsSearch{
				Available: "yes",
				SupportedParams: strings.Join([]string{
					ParamQuery,
					ParamIMDBID,
					ParamTMDBID,
					ParamTVDBID,
					ParamSeason,
					ParamEpisode,
					ParamYear,
				}, ","),
			},
			MovieSearch: CapsSearch{
				Available: "yes",
				SupportedParams: strings.Join([]string{
					ParamQuery,
					ParamIMDBID,
					ParamTMDBID,
					ParamYear,
				}, ","),
			},
			MusicSearch: CapsSearch{
				Available: "yes",
				SupportedParams: strings.Join([]string{
					ParamQuery,
					ParamArtist,
					ParamAlbum,
					ParamYear,
				}, ","),
			},
			AudioSearch: CapsSearch{
				Available: "yes",
				SupportedParams: strings.Join([]string{
					ParamQuery,
					ParamArtist,
					ParamAlbum,
					ParamYear,
				}, ","),
			},
			BookSearch: CapsSearch{
				Available: "yes",
				SupportedParams: strings.Join([]string{
					ParamQuery,
					ParamAuthor,
					ParamTitle,
					ParamYear,
					ParamISBN,
				}, ","),
			},
		},
		Categories: CapsCategories{
			Categories: TopLevelCategories,
		},
	}
}
