package seeds

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/spencernorton/DH-Waypoint/internal/catalogueguard"
	"github.com/spencernorton/DH-Waypoint/internal/csamblocklist"
	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/spencernorton/DH-Waypoint/internal/namepolicy"
	"github.com/spencernorton/DH-Waypoint/internal/protocol"
)

// Public UDP trackers never receive known private hashes, including qualified
// bitgrab tags (catalogueguard.PublicSQL).
func (s *Store) selectionAdmission() (string, []any) {
	return s.selectionAdmissionAt(3)
}

func (s *Store) selectionAdmissionAt(startParam int) (string, []any) {
	sql := catalogueguard.PublicSQL("t", fmt.Sprintf("$%d", startParam))
	args := []any{catalogueguard.TagWhitespace}
	if s.names.Enabled() {
		allowed, nameArgs := s.names.AllowsSQL("t.name", "t.info_hash")
		// AllowsSQL uses question placeholders; convert sequentially after the
		// caller's leading parameters and the shared whitespace argument.
		for i := range nameArgs {
			allowed = strings.Replace(allowed, "?", fmt.Sprintf("$%d", startParam+1+i), 1)
		}
		sql += " AND (" + allowed + ") AND NOT EXISTS(SELECT 1 FROM torrent_contents c WHERE c.info_hash=t.info_hash AND c.content_type='xxx')"
		args = append(args, nameArgs...)
	}
	return sql, args
}

// withAdmission freezes only the minimum current facts while use sends packets
// about these hashes and stores the answers. Evidence/canonical SHARE locks exclude independently
// inserted privacy facts, which have no parent FK. Ordered parent UPDATE locks
// exclude name/privacy changes and FK-backed child inserts; existing child
// SHARE locks exclude in-place classification/tag changes. A source lookup
// failure is returned, never stamped as tracker-unknown. The locks last as long
// as use runs, which the packet timeout bounds.
func (s *Store) withAdmission(ctx context.Context, hashes [][]byte, use func(pgx.Tx, [][]byte) error) error {
	if len(hashes) == 0 {
		return nil
	}
	for _, hash := range hashes {
		if len(hash) != 20 && len(hash) != 32 {
			return fmt.Errorf("seeds admission: expected full 20- or 32-byte hash")
		}
	}
	pool, err := s.pool.Get()
	if err != nil {
		return fmt.Errorf("seeds admission: acquire pool: %w", err)
	}
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		_ = tx.Rollback(cleanup)
	}()
	if _, err = tx.Exec(ctx, `SET LOCAL lock_timeout = '2s'`); err != nil {
		return err
	}
	locks := []string{`SELECT 1 FROM torrents WHERE info_hash=ANY($1::bytea[]) ORDER BY info_hash FOR UPDATE`}
	if s.names.Enabled() {
		locks = append(locks, `SELECT 1 FROM torrent_contents WHERE info_hash=ANY($1::bytea[]) ORDER BY info_hash,id FOR SHARE`)
	}
	for _, sql := range locks {
		locked, e := tx.Query(ctx, sql, hashes)
		if e != nil {
			return e
		}
		for locked.Next() {
			var one int
			if e = locked.Scan(&one); e != nil {
				locked.Close()
				return e
			}
		}
		e = locked.Err()
		locked.Close()
		if e != nil {
			return e
		}
	}
	// Take the per-hash parent lock before shared evidence locks. A packet
	// waiting behind another packet must not retain an evidence SHARE lock
	// that prevents an already-queued private writer from making progress.
	if _, err = tx.Exec(ctx, `LOCK TABLE label_evidence,torrent_canonical_labels IN SHARE MODE`); err != nil {
		return err
	}
	locked, err := tx.Query(ctx, `SELECT 1 FROM torrent_tags WHERE info_hash=ANY($1::bytea[]) ORDER BY info_hash,name FOR SHARE`, hashes)
	if err != nil {
		return err
	}
	for locked.Next() {
		var one int
		if err = locked.Scan(&one); err != nil {
			locked.Close()
			return err
		}
	}
	err = locked.Err()
	locked.Close()
	if err != nil {
		return err
	}
	rows, err := tx.Query(ctx, `SELECT t.info_hash,t.info_hash_v2,t.name,`+catalogueguard.PublicSQL("t", "$2")+`,
 EXISTS(SELECT 1 FROM torrent_contents c WHERE c.info_hash=t.info_hash AND c.content_type='xxx'),
 EXISTS(SELECT 1 FROM processor_publication_holds h WHERE h.info_hash=t.info_hash AND h.held),
 EXISTS(SELECT 1 FROM processor_exclusions pe WHERE pe.info_hash=t.info_hash),
 EXISTS(SELECT 1 FROM torrent_verdict_state vs WHERE vs.info_hash=t.info_hash AND vs.verdict IN ('quarantined','blacklisted','tombstoned'))
 FROM torrents t WHERE t.info_hash=ANY($1::bytea[]) ORDER BY t.info_hash FOR SHARE OF t`, hashes, catalogueguard.TagWhitespace)
	if err != nil {
		return err
	}
	allowedSet := map[string]bool{}
	for rows.Next() {
		var hash, hashV2 []byte
		var name string
		var public, adult, held, excluded, verdictBlocked bool
		if err = rows.Scan(&hash, &hashV2, &name, &public, &adult, &held, &excluded, &verdictBlocked); err != nil {
			rows.Close()
			return err
		}
		id, parseErr := protocol.NewInfoHash(hash)
		if parseErr != nil {
			rows.Close()
			return parseErr
		}
		var v2Ptr *protocol.InfoHash
		if len(hashV2) > 0 {
			if parsedV2, v2Err := protocol.NewInfoHash(hashV2); v2Err == nil {
				v2Ptr = &parsedV2
			}
		}
		// Never dispatch public UDP tracker scrapes for CSAM-blocklisted,
		// banned-keyword, held, processor-excluded, or verdict-blocked hashes.
		if held || excluded || verdictBlocked || csamblocklist.MatchesBannedKeyword(model.Torrent{Name: name}) {
			continue
		}
		if s.csam != nil {
			ids := protocol.TorrentIdentities{V2: v2Ptr}
			csamBlocked := false
			for _, candidate := range csamblocklist.ExpandIdentities(ids, id) {
				if csamblocklist.IsBlockedPrefetch(s.csam, candidate) {
					csamBlocked = true
					break
				}
			}
			if csamBlocked {
				continue
			}
		}
		classification := ""
		if adult {
			classification = "xxx"
		}
		decision := s.names.EvaluateClassified(id, name, classification)
		if !public {
			decision = namepolicy.Decision{Eligible: false, Reason: namepolicy.ReasonNotServed, Version: namepolicy.Version}
		}
		s.names.Observe("seeds_dispatch", decision)
		if decision.Eligible {
			allowedSet[string(hash)] = true
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	allowed := make([][]byte, 0, len(allowedSet))
	for _, hash := range hashes {
		if allowedSet[string(hash)] {
			allowed = append(allowed, hash)
		}
	}
	if err = use(tx, allowed); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
