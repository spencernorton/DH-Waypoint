package search

import (
	"context"
	"maps"
	"slices"

	"github.com/spencernorton/DH-Waypoint/internal/database/query"
	"github.com/spencernorton/DH-Waypoint/internal/model"
	"gorm.io/gen/field"
)

func hydrateContentAttributes(h contentAttributesHydrator) query.Option {
	return query.HydrateHasMany[
		ContentResultItem,
		model.ContentRef,
		model.ContentAttribute,
		model.ContentAttribute,
	](h)
}

type contentAttributesHydrator struct {
	metadataSource bool
}

func (contentAttributesHydrator) RootID(root ContentResultItem) (model.ContentRef, bool) {
	return root.Ref(), true
}

func (h contentAttributesHydrator) GetJoinSubs(
	ctx context.Context,
	dbCtx query.DBContext,
	ids []model.ContentRef,
) ([]model.ContentAttribute, error) {
	q := dbCtx.Query().ContentAttribute
	find := q.WithContext(ctx).Where(contentRefsIn(ids, q.ContentType, q.ContentSource, q.ContentID))
	if h.metadataSource {
		find = find.Preload(q.MetadataSource.RelationField)
	}

	var results []model.ContentAttribute
	err := find.UnderlyingDB().Find(&results).Error

	return results, err
}

func (contentAttributesHydrator) JoinSubToRootIDAndSub(
	a model.ContentAttribute,
) (model.ContentRef, model.ContentAttribute) {
	return model.ContentRef{Type: a.ContentType, Source: a.ContentSource, ID: a.ContentID}, a
}

func (contentAttributesHydrator) Hydrate(root *ContentResultItem, subs []model.ContentAttribute) {
	root.Attributes = subs
}

// contentRefsIn matches the rows of a page of titles by type, source and a list
// of IDs. Naming every title as a triple, as GORM's own preload does, costs
// PostgreSQL one index condition per title: 80 ms of planning for 370 titles.
func contentRefsIn(refs []model.ContentRef, contentType field.Field, source, id field.String) field.Expr {
	var alternatives []field.Expr
	for refType, sourceMap := range contentMapFromRefs(refs...) {
		for refSource, idMap := range sourceMap {
			alternatives = append(alternatives, field.And(
				contentType.Eq(refType),
				source.Eq(refSource),
				id.In(slices.Collect(maps.Keys(idMap))...),
			))
		}
	}

	return field.Or(alternatives...)
}
