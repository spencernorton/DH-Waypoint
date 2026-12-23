package search

import (
	"context"
	"gorm.io/gen"

	"github.com/spencernorton/DH-Waypoint/internal/database/dao"
	"github.com/spencernorton/DH-Waypoint/internal/database/query"
	"github.com/spencernorton/DH-Waypoint/internal/model"
)

type TorrentFilesResult = query.GenericResult[model.TorrentFile]

type TorrentFilesSearch interface {
	TorrentFiles(ctx context.Context, options ...query.Option) (TorrentFilesResult, error)
}

func (s search) TorrentFiles(ctx context.Context, options ...query.Option) (TorrentFilesResult, error) {
	return query.GenericQuery[model.TorrentFile](
		ctx,
		s.q,
		query.Options(append([]query.Option{query.SelectAll()}, options...)...),
		model.TableNameTorrentFile,
		func(ctx context.Context, q *dao.Query) query.SubQuery {
			base := q.TorrentFile.WithContext(ctx).ReadDB()
			// Bundle-first dual-read: the effective view exposes legacy-shaped
			// rows under the torrent_files alias every criterion expects.
			base = base.Scopes(func(d gen.Dao) gen.Dao {
				do := d.(*gen.DO)
				do.ReplaceDB(do.UnderlyingDB().Table("torrent_files_effective AS torrent_files"))
				return d
			})
			if s.adultPolicy != nil {
				predicate := s.adultPolicy.TorrentConditionForContext(ctx, model.TableNameTorrentFile)
				base = base.Scopes(func(d gen.Dao) gen.Dao {
					do := d.(*gen.DO)
					do.ReplaceDB(do.UnderlyingDB().Where(predicate))
					return d
				})
			}
			return query.GenericSubQuery[dao.ITorrentFileDo]{
				SubQuery: base,
			}
		},
	)
}
