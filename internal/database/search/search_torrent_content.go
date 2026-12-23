package search

import (
	"context"
	"database/sql"
	"time"

	"github.com/spencernorton/DH-Waypoint/internal/database/dao"
	"github.com/spencernorton/DH-Waypoint/internal/database/query"
	"github.com/spencernorton/DH-Waypoint/internal/leanmode"
	"github.com/spencernorton/DH-Waypoint/internal/model"
	"gorm.io/gen"
	"gorm.io/gen/field"
	"gorm.io/gorm"
)

type TorrentContentResultItem struct {
	query.ResultItem
	model.TorrentContent
	// Tsv shadows the stored search text, which is costly to parse and which
	// only PostgreSQL reads.
	Tsv unparsed `gorm:"column:tsv"`
}

type unparsed bool

func (*unparsed) Scan(any) error { return nil }

type TorrentContentResult = query.GenericResult[TorrentContentResultItem]

type TorrentContentSearch interface {
	TorrentContent(ctx context.Context, options ...query.Option) (TorrentContentResult, error)
}

// IdentifierTorrentContentSearch is an optional optimized consumer search.
// Other Search implementations retain the ordinary identifier criterion.
type IdentifierTorrentContentSearch interface {
	TorrentContentByIdentifiers(context.Context, []model.ContentRef, ...query.Option) (TorrentContentResult, error)
}

func (s search) TorrentContentByIdentifiers(ctx context.Context, refs []model.ContentRef, options ...query.Option) (result TorrentContentResult, err error) {
	refs = dedupeContentRefs(refs)
	// Exact-identity queries probe the content identity B-tree and episode_keys
	// GIN indexes directly; leaving ParadeDB BM25 enabled lets ep_text |||
	// hijack the plan into a full-catalog Tantivy scan on common episodes.
	options = append(append([]query.Option{query.WithBM25Search(false)}, options...), query.Where(torrentContentResolvedIdentifiersCriteria(ctx, refs)))
	if len(refs) == 0 {
		return s.TorrentContent(ctx, options...)
	}
	if len(refs) == 1 && refs[0].Source == model.SourceTmdb {
		if eps, ok := EpisodesHintFromContext(ctx); ok && len(eps) > 0 {
			db := s.q.TorrentContent.WithContext(ctx).UnderlyingDB()
			if _, hasEpIdx := DetectDBCapabilities(ctx, db); hasEpIdx {
				options = append(options, query.Where(TorrentContentEpisodeKeysCriteria(refs, eps)))
			}
		}
		return s.TorrentContent(ctx, options...)
	}
	// The lookup and page share one read snapshot under the caller's context.
	// Concurrent alias changes
	// cannot turn a pre-resolved key into an omitted or misidentified result.
	db := s.q.TorrentContent.WithContext(ctx).UnderlyingDB().Session(&gorm.Session{NewDB: true})
	err = db.Transaction(func(tx *gorm.DB) error {
		snapshot := s
		snapshot.q = dao.Use(tx)
		var queryErr error
		result, queryErr = snapshot.torrentContent(ctx, true, options...)
		return queryErr
	}, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	return result, err
}

func (s search) TorrentContent(ctx context.Context, options ...query.Option) (TorrentContentResult, error) {
	return s.torrentContent(ctx, false, options...)
}

func (s search) torrentContent(ctx context.Context, serial bool, options ...query.Option) (TorrentContentResult, error) {
	underlyingDB := s.q.TorrentContent.WithContext(ctx).UnderlyingDB()
	hasPayloadGate := s.adultPolicy.RequiresPayloadEvidence()
	newestPage, _ := ctx.Value(newestPageKey{}).(bool)
	pointReview := newestPage && s.adultPolicy.RequiresPublicationReview() && !hasPayloadGate
	bm25Enabled := !hasPayloadGate &&
		ResolveBM25Mode() != BM25ModeOff &&
		HasParadeDBBM25(ctx, underlyingDB)
	prefixOptions := []query.Option{query.SelectAll(), query.WithBM25Search(bm25Enabled)}
	if bm25Enabled {
		if extraCols := BM25ExtraColumns(ctx, underlyingDB); len(extraCols) > 0 {
			prefixOptions = append(prefixOptions, query.WithBM25ExtraColumns(extraCols...))
		}
	}
	if hasPayloadGate {
		prefixOptions = append(prefixOptions, query.WithoutRelevanceCap())
		if gate, ok := s.adultPolicy.PayloadGateConditionForContext(ctx, model.TableNameTorrentContent); ok {
			prefixOptions = append(prefixOptions, query.WithPayloadGatePrefix(gate))
		}
	}
	options = append(prefixOptions, options...)
	if s.adultPolicy != nil && s.adultPolicy.ExcludesAdult() {
		options = append(options, query.WithFacetExcludedValues(TorrentContentTypeFacetKey, "xxx"))
	}
	if s.leanStore != nil {
		if lp, ul, nv, active := s.leanStore.ActiveServingProfile(); active {
			if crit, critErr := leanmode.ServingWinnersCriteria(lp, ul, nv); critErr == nil {
				options = append(options, query.Where(crit))
			}
		}
	}
	execute := query.GenericQuery[TorrentContentResultItem]
	if serial {
		execute = query.GenericQuerySerial[TorrentContentResultItem]
	}
	return execute(
		ctx,
		s.q,
		query.Options(options...),
		model.TableNameTorrentContent,
		func(ctx context.Context, q *dao.Query) query.SubQuery {
			base := q.TorrentContent.WithContext(ctx).ReadDB()
			candidates := q.TorrentContent.WithContext(ctx).ReadDB()
			if s.adultPolicy != nil {
				predicate := s.adultPolicy.TorrentConditionForContext(ctx, model.TableNameTorrentContent)
				if pointReview {
					predicate = s.adultPolicy.CandidateTorrentConditionForContext(ctx, model.TableNameTorrentContent)
				}
				base = base.Scopes(func(d gen.Dao) gen.Dao {
					do := d.(*gen.DO)
					do.ReplaceDB(do.UnderlyingDB().Where(predicate))
					return d
				})
			}
			eligible := query.GenericSubQuery[dao.ITorrentContentDo]{
				SubQuery: base,
			}
			if s.adultPolicy != nil {
				// The candidate superset shares the same stored rows and client
				// filters. The complete serving policy remains on every winner.
				if gate, ok := s.adultPolicy.PayloadGateConditionForContext(ctx, model.TableNameTorrentContent); ok {
					candidates = candidates.Scopes(func(d gen.Dao) gen.Dao {
						do := d.(*gen.DO)
						do.ReplaceDB(do.UnderlyingDB().Where(gate))
						return d
					})
				}
				return query.WithCandidatePrefixSource(eligible, query.GenericSubQuery[dao.ITorrentContentDo]{SubQuery: candidates})
			}
			return eligible
		},
	)
}

func TorrentContentDefaultOption() query.Option {
	return query.Options(
		query.DefaultOption(),
		TorrentContentDefaultHydrate(),
		TorrentContentCoreJoins(),
		query.OrderBy(TorrentContentOrderByPublishedAt.Clauses(OrderDirectionDescending)...),
	)
}

func TorrentContentCoreJoins() query.Option {
	return query.Options(
		query.Join(func(q *dao.Query) []query.TableJoin {
			return []query.TableJoin{
				{
					Table: q.Torrent,
					On: []field.Expr{
						q.TorrentContent.InfoHash.EqCol(q.Torrent.InfoHash),
					},
					Type:      query.TableJoinTypeInner,
					AtMostOne: true, // full torrents primary key
				},
				{
					Table: q.Content,
					On: []field.Expr{
						q.TorrentContent.ContentType.EqCol(q.Content.Type),
						q.TorrentContent.ContentSource.EqCol(q.Content.Source),
						q.TorrentContent.ContentID.EqCol(q.Content.ID),
					},
					Type:      query.TableJoinTypeLeft,
					AtMostOne: true, // full content primary key
				},
			}
		}),
		ContentCoreJoins(),
	)
}

func TorrentContentDefaultHydrate() query.Option {
	return query.Options(
		HydrateTorrentContentTorrent(),
		HydrateTorrentContentContent(),
	)
}

type newestPageKey struct{}

// NewestTorrentContent answers a page in publication order. The planner cannot
// tell how many torrents are approved and sorts them all for a deep page, so
// this walks the publication index and checks each review by hash. Too few
// approvals may never fill the page: the walk gets two seconds, then the
// normal plan uses the rest of the request budget.
func NewestTorrentContent(ctx context.Context, s TorrentContentSearch, options ...query.Option) (TorrentContentResult, error) {
	walkCtx, cancel := context.WithTimeout(context.WithValue(ctx, newestPageKey{}, true), 2*time.Second)
	defer cancel()
	result, err := s.TorrentContent(walkCtx, options...)
	if err != nil && walkCtx.Err() == context.DeadlineExceeded && ctx.Err() == nil {
		return s.TorrentContent(ctx, options...)
	}
	return result, err
}

// TorrentContentTorznabOption is the lean default option for Torznab searches,
// hydrating only Torrent.Sources and Content.Attributes to skip six unused
// relation preload queries per request while emitting identical Torznab XML.
func TorrentContentTorznabOption() query.Option {
	return query.Options(
		query.DefaultOption(),
		TorrentContentTorznabHydrate(),
		TorrentContentCoreJoins(),
		query.OrderBy(TorrentContentOrderByPublishedAt.Clauses(OrderDirectionDescending)...),
	)
}

func TorrentContentTorznabHydrate() query.Option {
	return query.Options(
		HydrateTorrentContentTorrent(HydrateTorrentContentTorrentSourcesOnly()),
		HydrateTorrentContentContentAttributesOnly(),
	)
}

// torrentContentGroupKeySQL is the (content_type, content_source, content_id)
// grouping key — one distinct value per matched title.
const torrentContentGroupKeySQL = model.TableNameTorrentContent + ".content_type, " +
	model.TableNameTorrentContent + ".content_source, " +
	model.TableNameTorrentContent + ".content_id"

// torrentContentGroupInnerOrderSQL selects the representative torrent for each
// title: the group key (leading, as DISTINCT ON requires), then highest seeders
// (NULL treated as -1 so null-seeder torrents sort last, matching the existing
// seeders comparator in order_torrent_content.go), then info_hash as the final
// deterministic tiebreak (unique within a group, so the representative is a pure
// function of the current snapshot and offset pagination cannot dup/skip a
// title on account of a seeder tie).
const torrentContentGroupInnerOrderSQL = torrentContentGroupKeySQL +
	", COALESCE(" + model.TableNameTorrentContent + ".seeders, -1) DESC, " +
	model.TableNameTorrentContent + ".info_hash"

// TorrentContentGroupByContentOption collapses the search to one row per title
// (content), the representative being the highest-seeded torrent. It is
// matched-only: rows with no resolved content (content_id IS NULL) are excluded
// because grouping by a content key is undefined for them — the WHERE below is a
// global scope, so it also constrains the totalCount and the facet aggregations
// to the same matched corpus. Pair with the torrent_contents_content_group_idx
// covering index (migration 00036), whose column order mirrors the inner ORDER
// BY so Postgres feeds the Unique node from an ordered index scan.
func TorrentContentGroupByContentOption() query.Option {
	return query.Options(
		query.GroupByDistinctOn(torrentContentGroupKeySQL, torrentContentGroupInnerOrderSQL),
		query.GroupedCandidatePrefix(),
		query.Where(query.DBCriteria{
			SQL: model.TableNameTorrentContent + ".content_id IS NOT NULL",
		}),
	)
}
