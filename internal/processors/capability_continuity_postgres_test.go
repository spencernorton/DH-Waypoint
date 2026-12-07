package processors

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/spencernorton/DH-Waypoint/internal/serving"
	migrationssql "github.com/spencernorton/DH-Waypoint/migrations"
	"github.com/stretchr/testify/require"
)

func TestDecoupledCapabilityMigrationTriggerAndServingContinuityPostgres(t *testing.T) {
	_, p, mig := fixtureAt(t, 105)
	ctx := context.Background()

	// 0. Ensure a same-named constraint in another schema does not interfere with 00106 Up.
	_, err := p.Exec(ctx, `CREATE SCHEMA IF NOT EXISTS other_cap_schema`)
	require.NoError(t, err)
	_, err = p.Exec(ctx, `CREATE TABLE IF NOT EXISTS other_cap_schema.dummy (x int, CONSTRAINT processor_registry_cap_gens_nonneg CHECK (x >= 0))`)
	require.NoError(t, err)
	defer func() { _, _ = p.Exec(ctx, `DROP SCHEMA IF EXISTS other_cap_schema CASCADE`) }()

	// 1. Apply 00106 Up -> Down -> Up round-trip cleanly on real PostgreSQL!
	_, err = mig.Up(ctx)
	require.NoError(t, err)
	sqlDB := stdlib.OpenDB(*p.Config().ConnConfig)
	defer sqlDB.Close()
	goose.SetBaseFS(migrationssql.FS)
	require.NoError(t, goose.SetDialect("postgres"))
	require.NoError(t, goose.DownToContext(ctx, sqlDB, ".", 105))
	_, err = mig.Up(ctx)
	require.NoError(t, err)

	// 2. Seed active 00106-aware processor_registry row + approved review at safety_gen=10, policy_gen=10, exec_gen=10
	digOld := strings.Repeat("a", 64)
	digNew := strings.Repeat("b", 64)
	ih := seedTorrent(t, p, 226, "movie")
	_, err = p.Exec(ctx, `INSERT INTO processor_publication_sources(info_hash,revision) VALUES($1,1) ON CONFLICT(info_hash) DO UPDATE SET revision=1`, ih)
	require.NoError(t, err)

	manOld := `{"contract":"dh-waypoint.processor.v1","processor":{"id":"cap-test","version":"4.0.0","model_version":"v4","policy_version":"p4","artifact_digest":"` + digOld + `","capability_digests":{"safety_digest":"aaaaaaaaaaaaaaaaaaaaaaaa","policy_digest":"bbbbbbbbbbbbbbbbbbbbbbbb","core_digest":"cccccccccccccccccccccccc","mmgl_digest":"dddddddddddddddddddddddd"}},"capabilities":["classify","policy"]}`
	idOld := `{"id":"cap-test","version":"4.0.0","model_version":"v4","policy_version":"p4","artifact_digest":"` + digOld + `","capability_digests":{"safety_digest":"aaaaaaaaaaaaaaaaaaaaaaaa","policy_digest":"bbbbbbbbbbbbbbbbbbbbbbbb","core_digest":"cccccccccccccccccccccccc","mmgl_digest":"dddddddddddddddddddddddd"}}`
	_, err = p.Exec(ctx, `INSERT INTO processor_registry(id,generation,execution_generation,safety_generation,policy_generation,core_generation,mmgl_generation,revocation_generation,capability_write_seq,capability_digests,driver,endpoint,auth_env,mode,state,priority,selector,learning,manifest,configuration,observed,source)
 VALUES('cap-test',10,10,10,10,10,10,10,1,'{"safety_digest":"aaaaaaaaaaaaaaaaaaaaaaaa","policy_digest":"bbbbbbbbbbbbbbbbbbbbbbbb","core_digest":"cccccccccccccccccccccccc","mmgl_digest":"dddddddddddddddddddddddd"}'::jsonb,'http','http://127.0.0.1:1','NONE','apply','active',1,'{}'::jsonb,'{"enabled":false}'::jsonb,$1::jsonb,'{}'::jsonb,'{}'::jsonb,'api')
 ON CONFLICT(id) DO UPDATE SET execution_generation=10,safety_generation=10,policy_generation=10,core_generation=10,mmgl_generation=10,revocation_generation=10,capability_write_seq=processor_registry.capability_write_seq+1,manifest=$1::jsonb`, manOld)
	require.NoError(t, err)
	_, err = p.Exec(ctx, `INSERT INTO processor_publication_reviews(info_hash,processor_id,source_revision,execution_generation,safety_generation,policy_generation,core_generation,mmgl_generation,processor_identity,approved,reason,job_id,policy_contract)
 VALUES($1,'cap-test',1,10,10,10,10,10,$2::jsonb,true,'approved','job-10',$3)
 ON CONFLICT(info_hash,processor_id) DO UPDATE SET execution_generation=10,safety_generation=10,policy_generation=10,processor_identity=$2::jsonb,approved=true`, ih, idOld, serving.PublicationReviewPolicy)
	require.NoError(t, err)

	// 3. Pure core_digest upgrade -> exec_gen=11, core_gen=11, safety_gen=10, policy_gen=10, rev_gen=10
	manNew := `{"contract":"dh-waypoint.processor.v1","processor":{"id":"cap-test","version":"4.1.0","model_version":"v4.1","policy_version":"p4","artifact_digest":"` + digNew + `","capability_digests":{"safety_digest":"aaaaaaaaaaaaaaaaaaaaaaaa","policy_digest":"bbbbbbbbbbbbbbbbbbbbbbbb","core_digest":"eeeeeeeeeeeeeeeeeeeeeeee","mmgl_digest":"dddddddddddddddddddddddd"}},"capabilities":["classify","policy"]}`
	_, err = p.Exec(ctx, `UPDATE processor_registry SET generation=11,execution_generation=11,core_generation=11,capability_write_seq=capability_write_seq+1,manifest=$1::jsonb WHERE id='cap-test'`, manNew)
	require.NoError(t, err)

	polCont, err := serving.NewPolicy(serving.Config{
		RequiredProcessor:               "cap-test",
		RequiredProcessorArtifactDigest: digNew,
		PreviousProcessorArtifactDigest: digOld,
		AllowCapabilityContinuity:       true,
	}, []string{"siterip"}, []string{"mkv"})
	require.NoError(t, err)
	expr, ok := polCont.PublicationCandidateGate("torrents")
	require.True(t, ok)
	sqlQ := "SELECT count(*) FROM torrents WHERE torrents.info_hash=$1 AND " + expr.SQL
	idx := 2
	for strings.Contains(sqlQ, "?") {
		sqlQ = strings.Replace(sqlQ, "?", "$"+string(rune('0'+idx)), 1)
		idx++
	}
	args := append([]any{ih}, expr.Vars...)
	var cnt int
	require.NoError(t, p.QueryRow(ctx, sqlQ, args...).Scan(&cnt))
	require.Equal(t, 1, cnt, "pure core_digest upgrade with unchanged safety/policy must remain visible")

	// 4. Simulate pre-00106 legacy backend bumping execution_generation WITHOUT touching new columns -> DB trigger MUST clear capability gens (fail closed) & advance revocation_generation!
	_, err = p.Exec(ctx, `UPDATE processor_registry SET execution_generation=12 WHERE id='cap-test'`)
	require.NoError(t, err)
	var sg, pg, rg int64
	require.NoError(t, p.QueryRow(ctx, `SELECT safety_generation,policy_generation,revocation_generation FROM processor_registry WHERE id='cap-test'`).Scan(&sg, &pg, &rg))
	require.Equal(t, int64(0), sg)
	require.Equal(t, int64(0), pg)
	require.GreaterOrEqual(t, rg, int64(13))
	require.NoError(t, p.QueryRow(ctx, sqlQ, args...).Scan(&cnt))
	require.Equal(t, 0, cnt, "legacy execution_generation bump MUST revoke continuity approvals fail-closed via DB trigger")

	// 5. Simulate pre-00106 legacy backend deleting and re-inserting processor row reusing EXACT old execution_generation=10 -> BEFORE INSERT trigger MUST disable continuity (safety_gen=0) & advance revocation_generation!
	_, err = p.Exec(ctx, `DELETE FROM processor_registry WHERE id='cap-test'`)
	require.NoError(t, err)
	_, err = p.Exec(ctx, `INSERT INTO processor_registry(id,generation,execution_generation,driver,endpoint,auth_env,mode,state,priority,selector,learning,manifest,configuration,observed,source)
 VALUES('cap-test',10,10,'http','http://127.0.0.1:1','NONE','apply','active',1,'{}'::jsonb,'{"enabled":false}'::jsonb,$1::jsonb,'{}'::jsonb,'{}'::jsonb,'api')`, manNew)
	require.NoError(t, err)
	require.NoError(t, p.QueryRow(ctx, `SELECT safety_generation,policy_generation,revocation_generation FROM processor_registry WHERE id='cap-test'`).Scan(&sg, &pg, &rg))
	require.Equal(t, int64(0), sg)
	require.Equal(t, int64(0), pg)
	require.GreaterOrEqual(t, rg, int64(11))
	require.NoError(t, p.QueryRow(ctx, sqlQ, args...).Scan(&cnt))
	require.Equal(t, 0, cnt, "legacy DELETE+INSERT reusing exact revoked generation=10 MUST NOT revive revoked approvals")
}
