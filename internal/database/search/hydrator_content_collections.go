package search

import (
	"context"

	"github.com/spencernorton/DH-Waypoint/internal/database/query"
	"github.com/spencernorton/DH-Waypoint/internal/model"
)

func HydrateContentCollections() query.Option {
	return query.HydrateHasMany[
		ContentResultItem,
		model.ContentRef,
		model.ContentCollectionContent,
		model.ContentCollection,
	](
		contentCollectionsHydrator{},
	)
}

type contentCollectionsHydrator struct{}

func (contentCollectionsHydrator) RootID(root ContentResultItem) (model.ContentRef, bool) {
	return model.ContentRef{
		Type:   root.Type,
		Source: root.Source,
		ID:     root.ID,
	}, true
}

func (contentCollectionsHydrator) GetJoinSubs(
	ctx context.Context,
	dbCtx query.DBContext,
	ids []model.ContentRef,
) ([]model.ContentCollectionContent, error) {
	q := dbCtx.Query().ContentCollectionContent

	var results []model.ContentCollectionContent
	err := q.WithContext(ctx).
		Where(contentRefsIn(ids, q.ContentType, q.ContentSource, q.ContentID)).
		Preload(q.Collection.RelationField, q.Collection.MetadataSource.RelationField).
		UnderlyingDB().Find(&results).Error

	return results, err
}

func (contentCollectionsHydrator) JoinSubToRootIDAndSub(
	j model.ContentCollectionContent,
) (model.ContentRef, model.ContentCollection) {
	return model.ContentRef{
		Type:   j.ContentType,
		Source: j.ContentSource,
		ID:     j.ContentID,
	}, j.Collection
}

func (contentCollectionsHydrator) Hydrate(root *ContentResultItem, subs []model.ContentCollection) {
	root.Collections = subs
}
