package search

import (
	"strings"

	"github.com/spencernorton/DH-Waypoint/internal/database/query"
	"github.com/spencernorton/DH-Waypoint/internal/maps"
	"github.com/spencernorton/DH-Waypoint/internal/model"
	"gorm.io/gen"
)

type contentMap = map[model.ContentType]map[string]map[string]struct{}

func contentMapFromRefs(refs ...model.ContentRef) contentMap {
	m := make(contentMap)
	for _, ref := range refs {
		if _, ok := m[ref.Type]; !ok {
			m[ref.Type] = make(map[string]map[string]struct{})
		}

		if _, ok := m[ref.Type][ref.Source]; !ok {
			m[ref.Type][ref.Source] = make(map[string]struct{})
		}

		m[ref.Type][ref.Source][ref.ID] = struct{}{}
	}

	return m
}

func ContentCanonicalIdentifierCriteria(refs ...model.ContentRef) query.Criteria {
	return contentCanonicalIdentifierCriteria(contentMapFromRefs(refs...))
}

func contentCanonicalIdentifierCriteria(contentMap contentMap) query.Criteria {
	return query.GenCriteria(func(ctx query.DBContext) (query.Criteria, error) {
		q := ctx.Query()
		criteria := make([]query.Criteria, 0, len(contentMap))

		for contentType, sourceMap := range contentMap {
			for source, idMap := range sourceMap {
				conds := make([]gen.Condition, 0, 3)
				if !contentType.IsNil() {
					conds = append(conds, q.Content.Type.Eq(contentType.String()))
				}

				ids := make([]string, 0, len(idMap))
				for id := range idMap {
					ids = append(ids, id)
				}

				conds = append(conds,
					q.Content.Source.Eq(source),
					q.Content.ID.In(ids...),
				)
				criteria = append(criteria, query.RawCriteria{
					Query: q.Content.Where(conds...).UnderlyingDB(),
					Joins: maps.NewInsertMap(
						maps.MapEntry[string, struct{}]{Key: model.TableNameContent},
					),
				})
			}
		}

		return query.Or(criteria...), nil
	})
}

func ContentAlternativeIdentifierCriteria(refs ...model.ContentRef) query.Criteria {
	return contentAlternativeIdentifierCriteria(contentMapFromRefs(refs...))
}

func contentAlternativeIdentifierCriteria(contentMap contentMap) query.Criteria {
	return query.GenCriteria(func(ctx query.DBContext) (query.Criteria, error) {
		q := ctx.Query()
		criteria := make([]query.Criteria, 0, len(contentMap))

		for contentType, sourceMap := range contentMap {
			for source, idMap := range sourceMap {
				conds := make([]gen.Condition, 0, 6)
				if !contentType.IsNil() {
					conds = append(conds, q.ContentAttribute.ContentType.Eq(contentType))
				}

				ids := make([]string, 0, len(idMap))
				for id := range idMap {
					ids = append(ids, id)
				}

				if source == model.SourceISBN {
					// Literal source = 'isbn' ensures content_attributes_isbn_lookup_idx
					// (WHERE source = 'isbn') remains usable under generic pgx plans.
					placeholders := make([]string, len(ids))
					args := make([]interface{}, 0, len(ids)+1)
					var sqlConds []string
					if !contentType.IsNil() {
						sqlConds = append(sqlConds, "content_attributes.content_type = ?")
						args = append(args, contentType.String())
					}
					for i, id := range ids {
						placeholders[i] = "?"
						args = append(args, id)
					}
					sqlConds = append(sqlConds,
						"content_attributes.content_type = content.type",
						"content_attributes.content_source = content.source",
						"content_attributes.content_id = content.id",
						"content_attributes.source = 'isbn'",
						"content_attributes.value IN ("+strings.Join(placeholders, ",")+")",
					)
					criteria = append(criteria, query.RawCriteria{
						Query: "EXISTS (SELECT 1 FROM content_attributes WHERE " + strings.Join(sqlConds, " AND ") + ")",
						Args:  args,
						Joins: maps.NewInsertMap(
							maps.MapEntry[string, struct{}]{Key: model.TableNameContent},
						),
					})
					continue
				}

				if isLiteralGameSource(source) && (contentType.IsNil() || contentType == model.ContentTypeGame) {
					// Literal content_type = 'game', source = '<literal>', and key = 'id'
					// guarantee content_attributes_identifier_lookup_idx remains usable under
					// generic pgx plans and prevent numeric non-ID attributes from false-matching.
					placeholders := make([]string, len(ids))
					args := make([]interface{}, 0, len(ids))
					for i, id := range ids {
						placeholders[i] = "?"
						args = append(args, id)
					}
					sqlConds := []string{
						"content_attributes.content_type = 'game'",
						"content_attributes.content_type = content.type",
						"content_attributes.content_source = content.source",
						"content_attributes.content_id = content.id",
						"content_attributes.source = '" + source + "'",
						"content_attributes.key = 'id'",
						"content_attributes.value IN (" + strings.Join(placeholders, ",") + ")",
					}
					criteria = append(criteria, query.RawCriteria{
						Query: "EXISTS (SELECT 1 FROM content_attributes WHERE " + strings.Join(sqlConds, " AND ") + ")",
						Args:  args,
						Joins: maps.NewInsertMap(
							maps.MapEntry[string, struct{}]{Key: model.TableNameContent},
						),
					})
					continue
				}

				conds = append(conds,
					q.ContentAttribute.ContentType.EqCol(q.Content.Type),
					q.ContentAttribute.ContentSource.EqCol(q.Content.Source),
					q.ContentAttribute.ContentID.EqCol(q.Content.ID),
					q.ContentAttribute.Source.Eq(source),
					q.ContentAttribute.Value.In(ids...),
				)
				criteria = append(criteria, query.RawCriteria{
					Query: gen.Exists(
						q.ContentAttribute.Where(conds...),
					),
					Joins: maps.NewInsertMap(
						maps.MapEntry[string, struct{}]{Key: model.TableNameContent},
					),
				})
			}
		}

		return query.Or(criteria...), nil
	})
}

func ContentIdentifierCriteria(refs ...model.ContentRef) query.Criteria {
	m := contentMapFromRefs(refs...)

	return query.OrCriteria{
		Criteria: []query.Criteria{
			contentCanonicalIdentifierCriteria(m),
			contentAlternativeIdentifierCriteria(m),
		},
	}
}
