package classifier

import (
	"github.com/spencernorton/DH-Waypoint/internal/classifier/classification"
	"github.com/spencernorton/DH-Waypoint/internal/classifier/parsers"
	"github.com/spencernorton/DH-Waypoint/internal/model"
)

const parseVideoContentName = "parse_video_content"

type parseVideoContentAction struct{}

func (parseVideoContentAction) name() string {
	return parseVideoContentName
}

var parseVideoContentPayloadSpec = payloadLiteral[string]{
	literal:     parseVideoContentName,
	description: "Parse video-related attributes from the name of the current torrent",
}

func (parseVideoContentAction) compileAction(ctx compilerContext) (action, error) {
	if _, err := parseVideoContentPayloadSpec.Unmarshal(ctx); err != nil {
		return action{}, ctx.error(err)
	}

	return action{
		run: func(ctx executionContext) (classification.Result, error) {
			hadContentType := ctx.result.ContentType.Valid
			hadFullDate := ctx.result.Date.IsValid()

			parsed, err := parsers.ParseVideoContentWithOptions(ctx.torrent, ctx.result, parsers.ParseOptions{
				NoiseV2: ctx.parseNoiseV2,
			})
			cl := ctx.result
			if err != nil {
				return cl, err
			}
			cl.Merge(parsed)

			// A stored match is attached before the name is read. Languages the
			// name states still win over the content's original language.
			if cl.Content != nil && len(ctx.torrent.Hint.Languages) == 0 {
				cl.Languages = parsed.Languages
				cl.AttachContent(cl.Content)
			}

			// Season-pack size backstop: a season-only parse (season key present
			// but no episode numbers) on a small torrent is almost certainly a
			// single episode mis-classified as a complete-season pack due to an
			// unrecognised episode notation — or a single-file movie whose name
			// carried a stray bare "S\d+" token alongside a release year.
			//
			// When the backstop fires we clear Episodes so the release is no
			// longer presented as a season pack. If the torrent is a single-file
			// release with a release year and no explicit season-pack wording
			// (nor a pre-existing type or full date), revert ContentType back
			// to movie.
			//
			// The backstop is disabled when SingleEpisodeMaxBytes == 0.
			if shouldDemoteSmallSeasonOnly(ctx.torrent, cl.Episodes, ctx.singleEpisodeMaxBytes) {
				cl.Episodes = nil
				if !hadContentType &&
					!hadFullDate &&
					cl.ContentType.Valid &&
					cl.ContentType.ContentType == model.ContentTypeTvShow &&
					ctx.torrent.FilesStatus == model.FilesStatusSingle &&
					!cl.Date.Year.IsNil() &&
					!explicitSeasonPackRe.MatchString(ctx.torrent.Name) &&
					!explicitEpisodeOrPartRe.MatchString(ctx.torrent.Name) {
					cl.ContentType = model.NewNullContentType(model.ContentTypeMovie)
				}
			}

			return cl, nil
		},
	}, nil
}

// isSeasonOnlyPack reports true when episodes encodes at least one season key
// but every inner episode map is empty (i.e. the parse captured a whole-season
// token but no specific episode numbers).  This is the signature of a season
// pack or — falsely — a single episode whose notation was not recognised.
func isSeasonOnlyPack(episodes model.Episodes) bool {
	if len(episodes) == 0 {
		return false
	}
	for _, epMap := range episodes {
		if len(epMap) > 0 {
			// at least one season has specific episode numbers → not season-only
			return false
		}
	}
	return true
}

func (parseVideoContentAction) JSONSchema() JSONSchema {
	return parseVideoContentPayloadSpec.JSONSchema()
}
