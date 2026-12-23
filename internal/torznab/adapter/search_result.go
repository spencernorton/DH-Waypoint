package adapter

import (
	"net/url"
	"strconv"
	"strings"

	"github.com/spencernorton/DH-Waypoint/internal/classifier/parsers"
	"github.com/spencernorton/DH-Waypoint/internal/database/search"
	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/spencernorton/DH-Waypoint/internal/torznab"
	"time"
)

func consoleSubcategoryForPlatform(platform string) (int, bool) {
	switch parsers.CanonicalGamePlatform(platform) {
	case parsers.GamePlatformNDS:
		return torznab.CategoryConsoleNDS.ID, true
	case parsers.GamePlatformPSP:
		return torznab.CategoryConsolePSP.ID, true
	case parsers.GamePlatformWii:
		return torznab.CategoryConsoleWii.ID, true
	case parsers.GamePlatformXbox:
		return torznab.CategoryConsoleXbox.ID, true
	case parsers.GamePlatformXbox360:
		return torznab.CategoryConsoleXbox360.ID, true
	case parsers.GamePlatformPS3:
		return torznab.CategoryConsolePS3.ID, true
	case parsers.GamePlatform3DS:
		return torznab.CategoryConsole3DS.ID, true
	case parsers.GamePlatformXboxOne:
		return torznab.CategoryConsoleXboxOne.ID, true
	case parsers.GamePlatformPS4:
		// 1180 is strictly PlayStation 4 ONLY.
		return torznab.CategoryConsolePS4.ID, true
	case parsers.GamePlatformSwitch, parsers.GamePlatformWiiU,
		parsers.GamePlatformPS5, parsers.GamePlatformXboxSeries,
		parsers.GamePlatformGameCube, parsers.GamePlatformGBA,
		parsers.GamePlatformGBC, parsers.GamePlatformGB,
		parsers.GamePlatformNES, parsers.GamePlatformSNES,
		parsers.GamePlatformN64, parsers.GamePlatformPS1,
		parsers.GamePlatformPS2, parsers.GamePlatformDreamcast:
		// Nintendo Switch, PS5, Wii U, Xbox Series, and retro consoles use 1090 Console/Other + platform attr.
		return torznab.CategoryConsoleOther.ID, true
	default:
		return 0, false
	}
}

func consoleCategoryNameForSubID(subID int) string {
	switch subID {
	case torznab.CategoryConsoleNDS.ID:
		return torznab.CategoryConsoleNDS.Name
	case torznab.CategoryConsolePSP.ID:
		return torznab.CategoryConsolePSP.Name
	case torznab.CategoryConsoleWii.ID:
		return torznab.CategoryConsoleWii.Name
	case torznab.CategoryConsoleXbox.ID:
		return torznab.CategoryConsoleXbox.Name
	case torznab.CategoryConsoleXbox360.ID:
		return torznab.CategoryConsoleXbox360.Name
	case torznab.CategoryConsolePS3.ID:
		return torznab.CategoryConsolePS3.Name
	case torznab.CategoryConsoleOther.ID:
		return torznab.CategoryConsoleOther.Name
	case torznab.CategoryConsole3DS.ID:
		return torznab.CategoryConsole3DS.Name
	case torznab.CategoryConsoleXboxOne.ID:
		return torznab.CategoryConsoleXboxOne.Name
	case torznab.CategoryConsolePS4.ID:
		return torznab.CategoryConsolePS4.Name
	default:
		return torznab.CategoryConsole.Name
	}
}

func resolveGamePlatformForTorrentContent(tc model.TorrentContent) string {
	if tc.ReleaseAttributes != nil && tc.ReleaseAttributes.GamePlatform != "" {
		return parsers.CanonicalGamePlatform(tc.ReleaseAttributes.GamePlatform)
	}
	return ""
}

func resolveGamePlatformForResult(item search.TorrentContentResultItem) string {
	return resolveGamePlatformForTorrentContent(item.TorrentContent)
}

func torrentContentResultToTorznabResult(
	req torznab.SearchRequest,
	res search.TorrentContentResult,
	authoritativeZeroOnly bool,
	publicTrackers ...[]string,
) torznab.SearchResult {
	var trackers []string
	if len(publicTrackers) > 0 {
		trackers = publicTrackers[0]
	}
	entries := make([]torznab.SearchResultItem, 0, len(res.Items))
	for _, item := range res.Items {
		entries = append(entries, torrentContentResultItemToTorznabResultItem(item, authoritativeZeroOnly, trackers...))
	}

	total := res.TotalCount
	if total == 0 && len(entries) > 0 {
		total = req.Offset.Uint + uint(len(entries))
		if res.HasNextPage {
			total++
		}
	}

	return torznab.SearchResult{
		Channel: torznab.SearchResultChannel{
			Title: req.Profile.Title,
			Response: torznab.SearchResultResponse{
				Offset: req.Offset.Uint,
				Total:  total,
			},
			Items: entries,
		},
	}
}

func magnetURIForItem(t model.Torrent, publicTrackers []string) string {
	base := t.MagnetURI()
	if t.Private || len(publicTrackers) == 0 {
		return base
	}
	var sb strings.Builder
	sb.WriteString(base)
	for _, tr := range publicTrackers {
		sb.WriteString("&tr=")
		sb.WriteString(url.QueryEscape(tr))
	}
	return sb.String()
}

func torrentContentResultItemToTorznabResultItem(item search.TorrentContentResultItem, authoritativeZeroOnly bool, publicTrackers ...string) torznab.SearchResultItem {
	category := "Unknown"
	if item.ContentType.Valid {
		category = item.ContentType.ContentType.Label()
	}

	categoryID := torznab.CategoryOther.ID

	if item.ContentType.Valid {
		switch item.ContentType.ContentType {
		case model.ContentTypeMovie:
			categoryID = torznab.CategoryMovies.ID
		case model.ContentTypeTvShow:
			categoryID = torznab.CategoryTV.ID
		case model.ContentTypeMusic:
			categoryID = torznab.CategoryAudio.ID
		case model.ContentTypeEbook:
			categoryID = torznab.CategoryBooks.ID
		case model.ContentTypeComic:
			categoryID = torznab.CategoryBooksComics.ID
		case model.ContentTypeAudiobook:
			categoryID = torznab.CategoryAudioAudiobook.ID
		case model.ContentTypeSoftware:
			categoryID = torznab.CategoryPC.ID
		case model.ContentTypeGame:
			if subID, isConsole := consoleSubcategoryForPlatform(resolveGamePlatformForResult(item)); isConsole {
				categoryID = torznab.CategoryConsole.ID
				category = consoleCategoryNameForSubID(subID)
			} else {
				categoryID = torznab.CategoryPCGames.ID
			}
		case model.ContentTypeXxx:
			categoryID = torznab.CategoryXXX.ID
		}
	}

	// Anime is served under BOTH the generic TV category (5000) and the
	// dedicated TV/Anime subcategory (5070). Sonarr anime-type series query
	// and match on 5070 and use absolute numbering; without it, a correctly
	// classified anime is indistinguishable from ordinary TV. Anime-ness is
	// read from the persisted torrent_contents.is_anime flag, computed once at
	// classify time by the full deterministic detector (fansub-group bracket
	// anywhere, "Title - NNN" absolute shape, romaji season markers) — the same
	// signal the server-side cat=5070 filter reads, so browse and per-result
	// emission agree. Only TV gets 5070: the Newznab category set has no
	// anime-movie subcategory, so anime films stay under Movies (2000).
	animeTV := item.ContentType.Valid &&
		item.ContentType.ContentType == model.ContentTypeTvShow &&
		item.IsAnime
	if animeTV {
		category = torznab.CategoryTVAnime.Name
	}

	attrs := []torznab.SearchResultItemTorznabAttr{
		{
			AttrName:  torznab.AttrInfoHash,
			AttrValue: item.Torrent.InfoHash.String(),
		},
		{
			AttrName:  torznab.AttrMagnetURL,
			AttrValue: magnetURIForItem(item.Torrent, publicTrackers),
		},
		{
			AttrName:  torznab.AttrCategory,
			AttrValue: strconv.Itoa(categoryID),
		},
		{
			AttrName:  torznab.AttrSize,
			AttrValue: strconv.FormatUint(uint64(item.Torrent.Size), 10),
		},
	}

	// Movies and TV also state their SD, HD or UHD subcategory, so a client
	// that drops results outside the categories it asked for keeps them.
	for _, sub := range resolutionSubcategories(categoryID, item.VideoResolution) {
		attrs = append(attrs, torznab.SearchResultItemTorznabAttr{
			AttrName:  torznab.AttrCategory,
			AttrValue: strconv.Itoa(sub),
		})
	}

	// A Torznab item may carry multiple category attributes; add 5070 in
	// addition to the primary 5000 so category-agnostic TV queries still
	// match while anime-type series filtering on 5070 can find it.
	if animeTV {
		attrs = append(attrs, torznab.SearchResultItemTorznabAttr{
			AttrName:  torznab.AttrCategory,
			AttrValue: strconv.Itoa(torznab.CategoryTVAnime.ID),
		})
	}
	// Ebooks also state the Books/EBook subcategory (7020) alongside Books
	// (7000) so Readarr, Librarr, Shelfarr, and LazyLibrarian filters match
	// regardless of whether the client queries 7000 or 7020.
	if item.ContentType.Valid && item.ContentType.ContentType == model.ContentTypeEbook {
		attrs = append(attrs, torznab.SearchResultItemTorznabAttr{
			AttrName:  torznab.AttrCategory,
			AttrValue: strconv.Itoa(torznab.CategoryBooksEBook.ID),
		})
	}
	if item.ContentType.Valid && item.ContentType.ContentType == model.ContentTypeGame {
		plat := resolveGamePlatformForResult(item)
		if subID, isConsole := consoleSubcategoryForPlatform(plat); isConsole {
			attrs = append(attrs, torznab.SearchResultItemTorznabAttr{
				AttrName:  torznab.AttrCategory,
				AttrValue: strconv.Itoa(subID),
			})
		} else {
			attrs = append(attrs, torznab.SearchResultItemTorznabAttr{
				AttrName:  torznab.AttrCategory,
				AttrValue: strconv.Itoa(torznab.CategoryPC.ID),
			})
		}
		if label := parsers.GamePlatformLabel(plat); label != "" {
			attrs = append(attrs, torznab.SearchResultItemTorznabAttr{
				AttrName:  torznab.AttrPlatform,
				AttrValue: label,
			})
		}
		if item.ReleaseAttributes != nil {
			if item.ReleaseAttributes.DATVerified {
				attrs = append(attrs, torznab.SearchResultItemTorznabAttr{
					AttrName:  torznab.AttrDATVerified,
					AttrValue: "true",
				})
			}
			if item.ReleaseAttributes.OriginID != "" {
				attrs = append(attrs, torznab.SearchResultItemTorznabAttr{
					AttrName:  torznab.AttrOrigin,
					AttrValue: item.ReleaseAttributes.OriginID,
				})
			}
			if item.ReleaseAttributes.OriginCheckedAt != "" {
				attrs = append(attrs, torznab.SearchResultItemTorznabAttr{
					AttrName:  torznab.AttrOriginCheckedAt,
					AttrValue: item.ReleaseAttributes.OriginCheckedAt,
				})
			}
			if item.ReleaseAttributes.OriginProvenance != "" {
				attrs = append(attrs, torznab.SearchResultItemTorznabAttr{
					AttrName:  torznab.AttrProvenance,
					AttrValue: item.ReleaseAttributes.OriginProvenance,
				})
			}
		}
	}

	attrs = append(attrs, torznab.SearchResultItemTorznabAttr{
		AttrName:  torznab.AttrPublishDate,
		AttrValue: item.PublishedAt.Format(torznab.RssDateDefaultFormat),
	})

	// DHT / public magnet releases carry zero download ratio cost; emit
	// standard Torznab freeleech factors so *arr clients never penalize grabs.
	attrs = append(attrs,
		torznab.SearchResultItemTorznabAttr{
			AttrName:  torznab.AttrDownloadVolumeFactor,
			AttrValue: "0",
		},
		torznab.SearchResultItemTorznabAttr{
			AttrName:  torznab.AttrUploadVolumeFactor,
			AttrValue: "1",
		},
	)

	seeders := item.Torrent.Seeders()
	leechers := item.Torrent.Leechers()

	// A bloom-only zero is honest-unknown, not a real 0: omit the attr
	// so an *arr's minimumSeeders check treats the release as unknown
	// instead of rejecting a young, alive swarm. An authoritative
	// tracker verdict (any value, including 0) is always reported.
	emitSeeders := seeders.Valid &&
		(!authoritativeZeroOnly || seeders.Uint > 0 || trackerSeeders(item.Torrent.Sources).Valid)

	if emitSeeders {
		attrs = append(attrs, torznab.SearchResultItemTorznabAttr{
			AttrName:  torznab.AttrSeeders,
			AttrValue: strconv.Itoa(int(seeders.Uint)),
		})
	}

	// Freshness of the authoritative verdict: the 'tracker' source row's
	// updated_at is bumped on every positive/known-zero scrape (~daily
	// cadence), and the row is deleted on tracker-unknown — so presence of
	// this attr means "a tracker verified these counts at this time", and
	// absence keeps DHT-approximate counts honestly unlabelled. Zero extra
	// queries: sources are already preloaded for the seeders logic above.
	for _, src := range item.Torrent.Sources {
		if src.Source == model.SourceKeyTracker {
			attrs = append(attrs, torznab.SearchResultItemTorznabAttr{
				AttrName:  torznab.AttrSeedsCheckedAt,
				AttrValue: src.UpdatedAt.UTC().Format(time.RFC3339),
			})
			break
		}
	}

	if leechers.Valid {
		attrs = append(attrs, torznab.SearchResultItemTorznabAttr{
			AttrName:  torznab.AttrLeechers,
			AttrValue: strconv.Itoa(int(leechers.Uint)),
		})
	}

	// English availability (anime): straight from the persisted column —
	// zero extra queries. Absent = unknown or not anime (honest-unknown,
	// same convention as the seeders attr).
	if item.EnglishAudio.Valid {
		attrs = append(attrs, torznab.SearchResultItemTorznabAttr{
			AttrName:  torznab.AttrEnglishAudio,
			AttrValue: item.EnglishAudio.EnglishAudio.String(),
		})
	}

	if leechers.Valid && emitSeeders {
		attrs = append(attrs, torznab.SearchResultItemTorznabAttr{
			AttrName:  torznab.AttrPeers,
			AttrValue: strconv.Itoa(int(leechers.Uint) + int(seeders.Uint)),
		})
	}

	filesCount := 0
	switch {
	case item.FilesCount.Valid && item.FilesCount.Uint > 0:
		filesCount = int(item.FilesCount.Uint)
	case item.Torrent.FilesCount.Valid && item.Torrent.FilesCount.Uint > 0:
		filesCount = int(item.Torrent.FilesCount.Uint)
	case len(item.Torrent.Files) > 0:
		filesCount = len(item.Torrent.Files)
	case item.Torrent.FilesStatus == model.FilesStatusSingle:
		filesCount = 1
	}
	if filesCount > 0 {
		attrs = append(attrs, torznab.SearchResultItemTorznabAttr{
			AttrName:  torznab.AttrFiles,
			AttrValue: strconv.Itoa(filesCount),
		})
	}

	if !item.Content.ReleaseYear.IsNil() {
		attrs = append(attrs, torznab.SearchResultItemTorznabAttr{
			AttrName:  torznab.AttrYear,
			AttrValue: strconv.Itoa(int(item.Content.ReleaseYear)),
		})
	}

	if len(item.Episodes) > 0 {
		// should we be adding all seasons and episodes here?
		seasons := item.Episodes.SeasonEntries()
		attrs = append(attrs, torznab.SearchResultItemTorznabAttr{
			AttrName:  torznab.AttrSeason,
			AttrValue: strconv.Itoa(seasons[0].Season),
		})

		if len(seasons[0].Episodes) > 0 {
			attrs = append(attrs, torznab.SearchResultItemTorznabAttr{
				AttrName:  torznab.AttrEpisode,
				AttrValue: strconv.Itoa(seasons[0].Episodes[0]),
			})
		}
	}

	if item.VideoCodec.Valid {
		attrs = append(attrs, torznab.SearchResultItemTorznabAttr{
			AttrName:  torznab.AttrVideo,
			AttrValue: item.VideoCodec.VideoCodec.Label(),
		})
	}

	if item.VideoResolution.Valid {
		attrs = append(attrs, torznab.SearchResultItemTorznabAttr{
			AttrName:  torznab.AttrResolution,
			AttrValue: item.VideoResolution.VideoResolution.Label(),
		})
	}

	if item.ReleaseGroup.Valid {
		attrs = append(attrs, torznab.SearchResultItemTorznabAttr{
			AttrName:  torznab.AttrTeam,
			AttrValue: item.ReleaseGroup.String,
		})
	}
	if claims := item.ReleaseAttributes; claims != nil {
		values := map[string]string{
			torznab.AttrClaimedHDR:           strings.Join(claims.HDRFormats, ","),
			torznab.AttrClaimedAudio:         strings.Join(claims.AudioFormats, ","),
			torznab.AttrClaimedAudioFeatures: strings.Join(claims.AudioFeatures, ","),
			torznab.AttrClaimedRevision:      strings.Join(claims.Revisions, ","),
		}
		if claims.AudioChannels != nil {
			values[torznab.AttrClaimedAudioChannels] = *claims.AudioChannels
		}
		if claims.Encoder != nil {
			values[torznab.AttrClaimedEncoder] = *claims.Encoder
		}
		for _, key := range []string{torznab.AttrClaimedHDR, torznab.AttrClaimedAudio, torznab.AttrClaimedAudioChannels, torznab.AttrClaimedAudioFeatures, torznab.AttrClaimedRevision, torznab.AttrClaimedEncoder} {
			if value := values[key]; value != "" {
				attrs = append(attrs, torznab.SearchResultItemTorznabAttr{AttrName: key, AttrValue: value})
			}
		}
	}

	if tmdbID, ok := item.Content.Identifier("tmdb"); ok && positiveCatalogueID(tmdbID) {
		// Retain the legacy extension; Radarr reads the standard tmdbid field.
		attrs = append(attrs,
			torznab.SearchResultItemTorznabAttr{AttrName: torznab.AttrTmdb, AttrValue: tmdbID},
			torznab.SearchResultItemTorznabAttr{AttrName: torznab.AttrTmdbID, AttrValue: tmdbID})
	}
	if item.ContentType.Valid && item.ContentType.ContentType == model.ContentTypeTvShow {
		if tvdbID, ok := item.Content.Identifier("tvdb"); ok && positiveCatalogueID(tvdbID) {
			attrs = append(attrs, torznab.SearchResultItemTorznabAttr{AttrName: torznab.AttrTvdbID, AttrValue: tvdbID})
		}
	}

	if imdbID, ok := item.Content.Identifier("imdb"); ok && strings.HasPrefix(imdbID, "tt") && positiveCatalogueID(strings.TrimPrefix(imdbID, "tt")) {
		attrs = append(attrs, torznab.SearchResultItemTorznabAttr{
			AttrName:  torznab.AttrImdb,
			AttrValue: imdbID[2:],
		})
	}

	if item.ContentType.Valid && item.ContentType.ContentType == model.ContentTypeEbook {
		if title := strings.TrimSpace(item.Content.Title); title != "" {
			attrs = append(attrs, torznab.SearchResultItemTorznabAttr{
				AttrName:  torznab.AttrBookTitle,
				AttrValue: title,
			})
		}
		for _, a := range item.Content.Attributes {
			if a.Key == "author" && strings.TrimSpace(a.Value) != "" {
				attrs = append(attrs, torznab.SearchResultItemTorznabAttr{
					AttrName:  torznab.AttrAuthor,
					AttrValue: strings.TrimSpace(a.Value),
				})
				break
			}
		}
		if isbnVal, ok := item.Content.Identifier(model.SourceISBN); ok && strings.TrimSpace(isbnVal) != "" {
			attrs = append(attrs, torznab.SearchResultItemTorznabAttr{
				AttrName:  torznab.AttrISBN,
				AttrValue: strings.TrimSpace(isbnVal),
			})
		}
	}

	return torznab.SearchResultItem{
		Title:    item.Torrent.Name,
		Size:     item.Torrent.Size,
		Category: category,
		GUID:     item.InfoHash.String(),
		PubDate:  torznab.RSSDate(item.PublishedAt),
		Enclosure: torznab.SearchResultItemEnclosure{
			URL:    magnetURIForItem(item.Torrent, publicTrackers),
			Type:   "application/x-bittorrent;x-scheme-handler/magnet",
			Length: strconv.FormatUint(uint64(item.Torrent.Size), 10),
		},
		TorznabAttrs: attrs,
	}
}

// Arr parses catalogue identifiers as positive 32-bit integers.
func positiveCatalogueID(value string) bool {
	if value == "" {
		return false
	}
	for _, c := range value {
		if c < '0' || c > '9' {
			return false
		}
	}
	n, err := strconv.ParseInt(value, 10, 32)
	return err == nil && n > 0
}
