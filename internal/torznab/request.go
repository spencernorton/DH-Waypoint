package torznab

import (
	"github.com/spencernorton/DH-Waypoint/internal/model"
)

type SearchRequest struct {
	Profile Profile
	Query   string
	Type    string
	Cats    []int
	IMDBID  model.NullString
	TMDBID  model.NullString
	TVDBID  model.NullString
	Season  model.NullInt
	Episode model.NullInt
	// AirDate is the daily-show form of an episode request: Torznab
	// season=YYYY&ep=MM/DD. Zero when the request is not date-based.
	AirDate  model.Date
	Artist   string
	Album    string
	Author   string
	Title    string
	ISBN     model.NullString
	Year     model.NullInt
	Attrs    []string
	Extended bool
	Limit    model.NullUint
	Offset   model.NullUint
}
