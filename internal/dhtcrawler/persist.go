package dhtcrawler

import (
	"context"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/spencernorton/DH-Waypoint/internal/database/dao"
	"github.com/spencernorton/DH-Waypoint/internal/database/filebundles"
	"github.com/spencernorton/DH-Waypoint/internal/database/swarm"
	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/spencernorton/DH-Waypoint/internal/processor"
	"github.com/spencernorton/DH-Waypoint/internal/protocol"
	"gorm.io/gorm/clause"
)

// runPersistTorrents waits on the persistTorrents channel, and persists torrents to the database in batches.
// After persisting each batch it will publish a message to the classifier,
// and forward the hash on the scrape channel to attempt finding the seeders/leechers.
func (c *crawler) runPersistTorrents(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case is := <-c.persistTorrents.Out():
			torrentsToPersist := make([]*model.Torrent, 0, len(is))

			var torrentFilesToPersist []*model.TorrentFile
			var torrentTagsToPersist []*model.TorrentTag

			var torrentSourcesToPersist []*model.TorrentsTorrentSource

			var torrentPiecesToPersist []*model.TorrentPieces

			var queueJobsToPersist []*model.QueueJob

			hashMap := make(map[protocol.InfoHash]infoHashWithMetaInfo, len(is))

			var hashesToClassify []protocol.InfoHash

			flushHashesToClassify := func() {
				if len(hashesToClassify) > 0 {
					job, err := processor.NewQueueJob(processor.MessageParams{
						InfoHashes: hashesToClassify,
					},
						// short delay before classifying to allow time for the S/L scrape:
						model.QueueJobDelayBy(5*time.Second),
					)
					if err != nil {
						c.logger.Errorf("error creating queue job: %s", err.Error())
					} else {
						queueJobsToPersist = append(queueJobsToPersist, &job)
					}
				}

				hashesToClassify = make([]protocol.InfoHash, 0, classifyBatchSize)
			}
			flushHashesToClassify()

			for _, i := range is {
				if i.validated.Identities.V1 == nil && i.validated.Identities.V2 == nil {
					continue
				}
				identity := i.validated.Identities.Canonical()
				d := c.namePolicy.Evaluate(identity, i.validated.Info.BestName())
				if !d.Eligible {
					c.namePolicy.Observe("crawler_acquisition", d)
					continue
				}
				if _, ok := hashMap[identity]; ok {
					continue
				}

				i.nodeHasPeersForHash.identity = &identity
				hashMap[identity] = i

				t := model.TorrentFromMetadata(i.validated, "dht", c.savePieces, c.saveFilesThreshold)
				for _, f := range t.Files {
					fc := f
					torrentFilesToPersist = append(torrentFilesToPersist, &fc)
				}

				t.Files = nil
				for _, tag := range t.Tags {
					torrentTagsToPersist = append(torrentTagsToPersist, &tag)
				}
				t.Tags = nil
				for _, s := range t.Sources {
					sc := s
					torrentSourcesToPersist = append(torrentSourcesToPersist, &sc)
				}

				t.Sources = nil
				if c.savePieces && len(t.Pieces.Pieces) > 0 {
					pc := t.Pieces
					torrentPiecesToPersist = append(torrentPiecesToPersist, &pc)
					t.Pieces = model.TorrentPieces{}
				}

				torrentsToPersist = append(torrentsToPersist, &t)

				hashesToClassify = append(hashesToClassify, identity)
				if len(hashesToClassify) >= classifyBatchSize {
					flushHashesToClassify()
				}
			}

			flushHashesToClassify()
			if len(torrentsToPersist) == 0 {
				continue
			}

			if persistErr := c.dao.Transaction(func(tx *dao.Query) error {
				// A hash stored earlier without its metadata (an import) takes the
				// real size, and stays private once either side says so. gen refuses
				// any expression in ON CONFLICT, so this one statement uses the
				// underlying gorm handle; the expression is a constant.
				if err := tx.WithContext(ctx).Torrent.UnderlyingDB().Clauses(clause.OnConflict{
					Columns: []clause.Column{{Name: string(c.dao.Torrent.InfoHash.ColumnName())}},
					DoUpdates: append(clause.AssignmentColumns([]string{
						string(c.dao.Torrent.Name.ColumnName()),
						string(c.dao.Torrent.Size.ColumnName()),
						string(c.dao.Torrent.InfoHashV2.ColumnName()),
						string(c.dao.Torrent.FilesStatus.ColumnName()),
						string(c.dao.Torrent.FilesCount.ColumnName()),
						string(c.dao.Torrent.UpdatedAt.ColumnName()),
					}), clause.Assignment{
						Column: clause.Column{Name: string(c.dao.Torrent.Private.ColumnName())},
						Value:  clause.Expr{SQL: "torrents.private OR excluded.private"},
					}),
				}).CreateInBatches(torrentsToPersist, 100).Error; err != nil {
					return err
				}
				if len(torrentFilesToPersist) > 0 {
					mode, err := filebundles.WriteModeFromEnv()
					if err != nil {
						return err
					}
					if err := filebundles.PersistTorrentFiles(ctx, tx.WithContext(ctx).TorrentFile.UnderlyingDB(), mode, torrentFilesToPersist); err != nil {
						return err
					}
				}
				if len(torrentTagsToPersist) > 0 {
					if err := tx.WithContext(ctx).TorrentTag.Clauses(clause.OnConflict{
						DoNothing: true,
					}).CreateInBatches(torrentTagsToPersist, 100); err != nil {
						return err
					}
				}
				if err := tx.WithContext(ctx).TorrentsTorrentSource.Clauses(clause.OnConflict{
					DoNothing: true,
				}).CreateInBatches(torrentSourcesToPersist, 100); err != nil {
					return err
				}
				if c.savePieces && len(torrentPiecesToPersist) > 0 {
					if err := tx.WithContext(ctx).TorrentPieces.Clauses(clause.OnConflict{
						DoNothing: true,
					}).CreateInBatches(torrentPiecesToPersist, 10); err != nil {
						return err
					}
				}
				return tx.WithContext(ctx).QueueJob.CreateInBatches(queueJobsToPersist, 10)
			}); persistErr != nil {
				c.logger.Errorf("error persisting torrents: %s", persistErr)
			} else {
				c.persistedTotal.With(prometheus.Labels{"entity": "Torrent"}).Add(float64(len(torrentsToPersist)))
				c.logger.Debugw("persisted torrents", "count", len(torrentsToPersist))

				for _, i := range hashMap {
					select {
					case <-ctx.Done():
						return
					case c.scrape.In() <- i.nodeHasPeersForHash:
						continue
					}
				}
			}
		}
	}
}

const classifyBatchSize = 100

// runPersistSources waits on the persistSources channel for scraped torrents, and persists sources
// (which includes discovery date, seeders and leechers) to the database in batches.
func (c *crawler) runPersistSources(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case scrapes := <-c.persistSources.Out():
			count, err := c.persistScrapes(ctx, scrapes)
			if err != nil {
				c.logger.Errorf("error persisting torrent sources: %s", err)
				continue
			}
			c.persistedTotal.With(prometheus.Labels{"entity": "TorrentsTorrentSource"}).Add(float64(count))
			c.logger.Debugw("persisted torrent sources", "count", count)
		}
	}
}

// Lock surviving torrents in the same order as the tracker writer. A scrape
// that raced a removal must not fail the entire batch or recreate its source.
const upsertScrapesSQL = `WITH live AS MATERIALIZED (
	SELECT t.info_hash, s.seeders, s.leechers
	FROM unnest($1::bytea[], $2::int[], $3::int[]) AS s(info_hash,seeders,leechers)
	JOIN torrents t ON t.info_hash = s.info_hash
	ORDER BY t.info_hash FOR UPDATE OF t
)
INSERT INTO torrents_torrent_sources(source,info_hash,seeders,leechers,created_at,updated_at)
SELECT 'dht',info_hash,seeders,leechers,now(),now() FROM live
ON CONFLICT (info_hash,source) DO UPDATE SET
	seeders = excluded.seeders, leechers = excluded.leechers,
	updated_at = excluded.updated_at,
	published_at = CASE WHEN torrents_torrent_sources.published_at < '2000-01-01'
		THEN NULL ELSE torrents_torrent_sources.published_at END`

func (c *crawler) persistScrapes(ctx context.Context, scrapes []infoHashWithScrape) (int64, error) {
	// BEP 33 estimates a union of observations. Summing overcounts shared
	// peers, while keeping only the first reply drops distinct observations.
	merged := make(map[protocol.InfoHash]*infoHashWithScrape, len(scrapes))
	for i := range scrapes {
		s := &scrapes[i]
		identity := protocol.InfoHashV1(s.infoHash)
		if s.identity != nil {
			identity = *s.identity
		}
		if prev := merged[identity]; prev != nil {
			if err := prev.bfsd.Merge(&s.bfsd); err != nil {
				return 0, err
			}
			if err := prev.bfpe.Merge(&s.bfpe); err != nil {
				return 0, err
			}
		} else {
			merged[identity] = s
		}
	}
	hashes := make([][]byte, 0, len(merged))
	seeders := make([]int32, 0, len(merged))
	leechers := make([]int32, 0, len(merged))
	for h, s := range merged {
		// A saturated filter has no finite estimate. Do not turn it into zero.
		if s.bfsd.BitSet().Count() == s.bfsd.Cap() || s.bfpe.BitSet().Count() == s.bfpe.Cap() {
			continue
		}
		hashes = append(hashes, h.Bytes())
		seeders = append(seeders, int32(s.bfsd.ApproximatedSize()))
		leechers = append(leechers, int32(s.bfpe.ApproximatedSize()))
	}
	if len(hashes) == 0 {
		return 0, nil
	}
	var count int64
	err := c.dao.Transaction(func(tx *dao.Query) error {
		conn := tx.WithContext(ctx).TorrentsTorrentSource.UnderlyingDB().Statement.ConnPool
		res, err := conn.ExecContext(ctx, upsertScrapesSQL, hashes, seeders, leechers)
		if err != nil {
			return err
		}
		count, err = res.RowsAffected()
		if err != nil || count == 0 {
			return err
		}
		// The next statement sees both our writes and a tracker transaction
		// that committed while we waited. Changed counts emit swarm outbox rows.
		_, err = conn.ExecContext(ctx, swarm.SyncCountsSQL, hashes)
		return err
	})
	if err != nil {
		return 0, err
	}
	return count, nil
}
