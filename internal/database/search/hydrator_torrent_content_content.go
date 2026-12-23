package search

import (
	"context"

	"github.com/spencernorton/DH-Waypoint/internal/database/query"
	"github.com/spencernorton/DH-Waypoint/internal/model"
)

func HydrateTorrentContentContent() query.Option {
	return hydrateTorrentContentContent(ContentDefaultPreload(), ContentDefaultHydrate())
}

// HydrateTorrentContentContentWithoutAttributes skips the attributes, which are
// most of the rows behind a page of releases.
func HydrateTorrentContentContentWithoutAttributes() query.Option {
	return hydrateTorrentContentContent(ContentDefaultPreload(), HydrateContentCollections())
}

// HydrateTorrentContentContentAttributesOnly preloads Content and its external
// identifier Attributes without querying MetadataSource or Collections.
func HydrateTorrentContentContentAttributesOnly() query.Option {
	return hydrateTorrentContentContent(ContentAttributesOnly())
}

func hydrateTorrentContentContent(contentOptions ...query.Option) query.Option {
	return query.HydrateHasOne[TorrentContentResultItem, model.Content, model.ContentRef](
		torrentContentContentHydrator{contentOptions},
	)
}

type torrentContentContentHydrator struct {
	contentOptions []query.Option
}

func (torrentContentContentHydrator) RootToSubID(root TorrentContentResultItem) (model.ContentRef, bool) {
	ref := root.ContentRef()
	return ref.Val, ref.Valid
}

func (h torrentContentContentHydrator) GetSubs(
	ctx context.Context,
	dbCtx query.DBContext,
	ids []model.ContentRef,
) ([]model.Content, error) {
	contentResult, contentErr := search{q: dbCtx.Query()}.Content(ctx, append(
		[]query.Option{query.Where(ContentCanonicalIdentifierCriteria(ids...))}, h.contentOptions...)...)
	if contentErr != nil {
		return nil, contentErr
	}

	content := make([]model.Content, 0, len(contentResult.Items))
	for _, c := range contentResult.Items {
		content = append(content, c.Content)
	}

	return content, nil
}

func (torrentContentContentHydrator) SubID(item model.Content) model.ContentRef {
	return item.Ref()
}

func (torrentContentContentHydrator) Hydrate(root *TorrentContentResultItem, sub model.Content) {
	root.Content = sub
}

func (torrentContentContentHydrator) MustSucceed() bool {
	return true
}
