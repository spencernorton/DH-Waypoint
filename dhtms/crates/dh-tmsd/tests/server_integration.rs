use dh_tmsd::engine::EngineHost;
use dh_tmsd::fixture::build_synthetic_fixture;
use dh_tmsd::http::serve_unix;
use serde_json::Value;
use std::io::{Read, Write};
use std::os::unix::net::UnixStream;
use std::path::Path;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::Arc;
use std::time::Duration;

fn unix_req(
    sock: &Path,
    method: &str,
    path: &str,
    body: Option<&str>,
    token: Option<&str>,
) -> (u16, Value) {
    let mut s = UnixStream::connect(sock).expect("connect unix sock");
    let b = body.unwrap_or("");
    let auth_hdr = token
        .map(|t| format!("X-DHTMS-Token: {t}\r\n"))
        .unwrap_or_default();
    let raw = format!(
        "{method} {path} HTTP/1.1\r\nHost: localhost\r\n{auth_hdr}Content-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{b}",
        b.len()
    );
    s.write_all(raw.as_bytes()).unwrap();
    let mut resp = String::new();
    s.read_to_string(&mut resp).unwrap();
    let (hdr, json_body) = resp.split_once("\r\n\r\n").expect("http framing");
    let status: u16 = hdr
        .lines()
        .next()
        .unwrap()
        .split_whitespace()
        .nth(1)
        .unwrap()
        .parse()
        .unwrap();
    let v: Value = serde_json::from_str(json_body).expect("json response");
    (status, v)
}

#[test]
fn unix_socket_full_contract_auth_policy_egress_v2_swarm_and_fail_closed_lease() {
    let base = std::env::temp_dir().join(format!(
        "dh_tmsd_integ_{}_{}",
        std::process::id(),
        std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .unwrap()
            .as_nanos()
    ));
    let _ = std::fs::remove_dir_all(&base);
    let db_root = base.join("db");
    let wal_dir = base.join("wal");
    let sock_path = base.join("dh-tmsd.sock");
    let tok = "test-shared-secret-token";

    build_synthetic_fixture(&db_root).expect("build fixture");
    let engine = Arc::new(
        EngineHost::open_or_init(&db_root, &wal_dir, 42, 60_000, true).expect("open host"),
    );
    let shutdown = Arc::new(AtomicBool::new(false));
    let sh_srv = Arc::clone(&shutdown);
    let sock_srv = sock_path.clone();
    let srv_tok = Some(Arc::new(tok.to_string()));
    let srv_handle = std::thread::spawn(move || {
        serve_unix(engine, &sock_srv, srv_tok, sh_srv).expect("serve_unix");
    });

    for _ in 0..100 {
        if sock_path.exists() {
            break;
        }
        std::thread::sleep(Duration::from_millis(10));
    }

    // 1. Health check (exempt from token auth for container HEALTHCHECK)
    let (st, v) = unix_req(&sock_path, "GET", "/v1/health", None, None);
    assert_eq!(st, 200);
    assert_eq!(v["status"], "ok");
    assert_eq!(v["lease_active"], true);
    assert_eq!(v["num_docs"], 100);

    // 1b. Missing or wrong token MUST return 401 Unauthorized on data/mutation endpoints!
    let (st, v) = unix_req(
        &sock_path,
        "POST",
        "/v1/search",
        Some(r#"{"query":"usual suspects","mode":"and","tier":"pub","limit":20}"#),
        None,
    );
    assert_eq!(st, 401);
    assert_eq!(v["code"], "unauthorized");

    // 2. Search "usual suspects" under pub tier using server wall clock (NO now_epoch needed!)
    let (st, v) = unix_req(
        &sock_path,
        "POST",
        "/v1/search",
        Some(
            r#"{"query":"usual suspects","mode":"and","tier":"pub","limit":20,"include_facets":true,"include_files":true}"#,
        ),
        Some(tok),
    );
    assert_eq!(st, 200);
    let docs = v["docs"].as_array().unwrap();
    assert_eq!(
        docs.len(),
        1,
        "only the 1 clean pub_approved doc must appear"
    );
    let v1_hex = docs[0]["info_hash_v1"].as_str().unwrap().to_string();
    let v2_hex = docs[0]["info_hash_v2"].as_str().unwrap().to_string();
    assert_eq!(v1_hex.len(), 40);
    assert_eq!(v2_hex.len(), 64);
    assert!(docs[0]["magnet_xt"]
        .as_str()
        .unwrap()
        .starts_with("urn:btih:"));
    assert_eq!(docs[0]["files"].as_array().unwrap().len(), 2);

    // 3. Adult FC2-PPV MUST NOT appear in search even under base tier!
    let (st, v) = unix_req(
        &sock_path,
        "POST",
        "/v1/search",
        Some(r#"{"query":"fc2 ppv","mode":"and","tier":"base","limit":20}"#),
        Some(tok),
    );
    assert_eq!(st, 200);
    assert_eq!(v["docs"].as_array().unwrap().len(), 0);

    // 4. Accented title search & unlinked fallback (Amelie -> finds both linked and CT_UNKNOWN unlinked!)
    let (st, v) = unix_req(
        &sock_path,
        "POST",
        "/v1/lookup",
        Some(
            r#"{"content_type":1,"content_source":"tmdb","content_id":"102","tier":"base","limit":20}"#,
        ),
        Some(tok),
    );
    assert_eq!(st, 200);
    assert_eq!(v["linked"].as_array().unwrap().len(), 1);
    assert_eq!(v["unlinked"].as_array().unwrap().len(), 1);

    // 5. TV episode range lookup S01E03 (expanded from S01E02-E04!) + 800-file S02 pack hydration!
    let (st, v) = unix_req(
        &sock_path,
        "POST",
        "/v1/lookup",
        Some(
            r#"{"content_type":2,"content_source":"tmdb","content_id":"201","season":1,"episode":3,"tier":"pub","limit":20}"#,
        ),
        Some(tok),
    );
    assert_eq!(st, 200);
    assert_eq!(v["linked"].as_array().unwrap().len(), 1);
    let (st, v) = unix_req(
        &sock_path,
        "POST",
        "/v1/lookup",
        Some(
            r#"{"content_type":2,"content_source":"tmdb","content_id":"201","season":2,"episode":5,"tier":"pub","limit":20,"include_files":true}"#,
        ),
        Some(tok),
    );
    assert_eq!(st, 200);
    assert_eq!(v["linked"][0]["files"].as_array().unwrap().len(), 800);

    // 6. Revoke by BEP-52 v2 64-hex hash -> immediately blocks v1 identity at egress!
    let (st, v) = unix_req(
        &sock_path,
        "POST",
        "/v1/policy/revoke",
        Some(&format!(
            r#"{{"info_hash":"{v2_hex}","reason":"csam_delete","pg_lsn":100,"sync":true}}"#
        )),
        Some(tok),
    );
    assert_eq!(st, 200);
    assert_eq!(v["ok"], true);
    let (st, v) = unix_req(
        &sock_path,
        "POST",
        "/v1/hash/lookup",
        Some(&format!(r#"{{"info_hash":"{v1_hex}","tier":"base"}}"#)),
        Some(tok),
    );
    assert_eq!(st, 200);
    assert_eq!(v["found"], true);
    assert_eq!(
        v["eligible"], false,
        "v2 revocation MUST atomically revoke v1 identity!"
    );

    // 7. Swarm durable update + select-stale + checkpoint
    let (st, v) = unix_req(
        &sock_path,
        "POST",
        "/v1/swarm/select-stale",
        Some(r#"{"limit":10,"min_age_min":10}"#),
        Some(tok),
    );
    assert_eq!(st, 200);
    let stale_items = v["items"].as_array().unwrap();
    assert!(!stale_items.is_empty());
    let first_hash = stale_items[0]["info_hash_v1"].as_str().unwrap();
    let (st, v) = unix_req(
        &sock_path,
        "POST",
        "/v1/swarm/update",
        Some(&format!(
            r#"{{"updates":[{{"info_hash":"{first_hash}","seeders":777,"leechers":33,"checked_epoch_min":30000050}}],"sync":true}}"#
        )),
        Some(tok),
    );
    assert_eq!(st, 200);
    assert_eq!(v["applied"], 1);
    let (st, _) = unix_req(
        &sock_path,
        "POST",
        "/v1/swarm/checkpoint",
        Some("{}"),
        Some(tok),
    );
    assert_eq!(st, 200);

    // 8. Live L0 upsert
    let (st, v) = unix_req(
        &sock_path,
        "POST",
        "/v1/l0/upsert",
        Some(
            r#"{"docs":[{"doc_id":10,"name":"Reclassified.Live.2026.1080p","content_type":1,"published_epoch":1800000050,"created_epoch":1800000050}],"sync":true}"#,
        ),
        Some(tok),
    );
    assert_eq!(st, 200);
    assert_eq!(v["l0_count"], 1);

    // 9. Expire governance lease -> stale LSN renew MUST fail -> reads MUST fail closed 503 -> newer LSN recovers!
    let (st, _) = unix_req(
        &sock_path,
        "POST",
        "/v1/policy/lease",
        Some(r#"{"pg_lsn":101,"ttl_ms":0}"#),
        Some(tok),
    );
    assert_eq!(st, 200);
    let (st, _) = unix_req(
        &sock_path,
        "POST",
        "/v1/policy/lease",
        Some(r#"{"pg_lsn":101,"ttl_ms":60000}"#),
        Some(tok),
    );
    assert_eq!(st, 400, "stale pg_lsn <= expired fence must be rejected");
    let (st, v) = unix_req(
        &sock_path,
        "POST",
        "/v1/search",
        Some(r#"{"query":"amelie","tier":"pub","limit":10}"#),
        Some(tok),
    );
    assert_eq!(st, 503);
    assert_eq!(v["code"], "lease_expired");

    let (st, _) = unix_req(
        &sock_path,
        "POST",
        "/v1/policy/lease",
        Some(r#"{"pg_lsn":102,"ttl_ms":60000}"#),
        Some(tok),
    );
    assert_eq!(st, 200);
    let (st, v) = unix_req(&sock_path, "GET", "/v1/dashstats?tier=pub", None, Some(tok));
    assert_eq!(st, 200);
    assert!(v["movies_30d"].as_u64().unwrap() >= 1);

    shutdown.store(true, Ordering::Release);
    srv_handle.join().unwrap();
    let _ = std::fs::remove_dir_all(&base);
}

#[test]
fn empty_volume_boot_ndjson_generation_build_and_hot_reload() {
    let base = std::env::temp_dir().join(format!(
        "dh_tmsd_empty_build_{}_{}",
        std::process::id(),
        std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .unwrap()
            .as_nanos()
    ));
    let _ = std::fs::remove_dir_all(&base);
    let db_root = base.join("db");
    let wal_dir = base.join("wal");
    let sock_path = base.join("dh-tmsd.sock");
    let tok = "build-test-token";

    // Boot directly on an empty directory with NO prior init-fixture!
    let host = Arc::new(
        EngineHost::open_or_init(&db_root, &wal_dir, 1, 60_000, false)
            .expect("empty volume open_or_init must succeed"),
    );
    let shutdown = Arc::new(AtomicBool::new(false));
    let sock_clone = sock_path.clone();
    let host_clone = Arc::clone(&host);
    let shut_clone = Arc::clone(&shutdown);
    let srv = std::thread::spawn(move || {
        serve_unix(
            host_clone,
            &sock_clone,
            Some(Arc::new(tok.to_string())),
            shut_clone,
        )
        .unwrap();
    });
    for _ in 0..100 {
        if sock_path.exists() {
            break;
        }
        std::thread::sleep(Duration::from_millis(10));
    }

    // 1. Empty volume health is 200 OK (lease_active=false) and reads fail closed (503) until built
    let (st, h0) = unix_req(&sock_path, "GET", "/v1/health", None, None);
    assert_eq!(st, 200);
    assert_eq!(h0["generation_id"], 0);
    assert_eq!(h0["num_docs"], 0);
    assert_eq!(h0["lease_active"], false);

    let (st, s0) = unix_req(
        &sock_path,
        "POST",
        "/v1/search",
        Some(r#"{"query":"horizon","tier":"base"}"#),
        Some(tok),
    );
    assert_eq!(st, 503);
    assert_eq!(s0["code"], "lease_expired");

    // 2. Unauthenticated /v1/generation/build rejected immediately with 401
    let (st, _) = unix_req(&sock_path, "POST", "/v1/generation/build", Some(""), None);
    assert_eq!(st, 401);

    // 3. Stream NDJSON generation with >12 files (file #20 token), private doc, and authoritative Go policy flags
    let mut files_json = Vec::new();
    for idx in 0..24 {
        let fname = if idx == 20 {
            "Bonus/DeepNeedleEpisode20.mkv".to_string()
        } else {
            format!("Disc1/Track_{idx:02}.mkv")
        };
        files_json.push(format!(
            r#"{{"path":"{fname}","size":1048576,"extension":"mkv"}}"#
        ));
    }
    let now_s = std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .unwrap()
        .as_secs() as u32;
    let ndjson = format!(
        concat!(
            r#"{{"kind":"header","pg_lsn":42,"lease_ttl_ms":60000,"pg_lsn_text":"0/2A"}}"#,
            "\n",
            r#"{{"kind":"catalog","entity_id":1,"content_type":1,"source":"tmdb","id":"550","title":"Horizon Zero","year":2025}}"#,
            "\n",
            r#"{{"kind":"doc","info_hash_v1":"1111111111111111111111111111111111111111","name":"Horizon.Zero.2025.2160p.WEB-DL-GRP","content_type":1,"entity_id":1,"year":2025,"published_epoch":{now},"created_epoch":{now},"files":[{files}],"authoritative_policy":true,"pub_approved":true,"payload_expires_epoch":{exp},"seeders":42,"leechers":3}}"#,
            "\n",
            r#"{{"kind":"doc","info_hash_v1":"2222222222222222222222222222222222222222","name":"Horizon.Zero.Private.2025.1080p","content_type":1,"entity_id":1,"year":2025,"published_epoch":{now},"created_epoch":{now},"is_private":true,"authoritative_policy":true,"pub_approved":true}}"#,
            "\n",
            r#"{{"kind":"doc","info_hash_v1":"3333333333333333333333333333333333333333","name":"Horizon.Zero.Blocked.2025.1080p","content_type":1,"entity_id":1,"year":2025,"published_epoch":{now},"created_epoch":{now},"authoritative_policy":true,"adult":true,"pub_approved":true}}"#,
            "\n"
        ),
        now = now_s,
        exp = now_s + 3600,
        files = files_json.join(","),
    );
    let (st, built) = unix_req(
        &sock_path,
        "POST",
        "/v1/generation/build",
        Some(&ndjson),
        Some(tok),
    );
    assert_eq!(st, 200, "build failed: {built}");
    assert_eq!(built["generation_id"], 1);
    assert_eq!(built["num_docs"], 3);
    assert_eq!(built["pg_lsn"], 42);

    // 4. Verify live hot-swapped search: only public non-adult doc returned, and >12 file token matches!
    let (st, s1) = unix_req(
        &sock_path,
        "POST",
        "/v1/search",
        Some(r#"{"query":"deepneedleepisode20","tier":"payload"}"#),
        Some(tok),
    );
    assert_eq!(st, 200);
    let docs = s1["docs"].as_array().unwrap();
    assert_eq!(
        docs.len(),
        1,
        "expected >12 file token match in payload tier: {s1}"
    );
    assert_eq!(
        docs[0]["info_hash_v1"],
        "1111111111111111111111111111111111111111"
    );

    // 5. Verify /v1/reload preserves generation cleanly
    let (st, rel) = unix_req(
        &sock_path,
        "POST",
        "/v1/reload",
        Some(r#"{"pg_lsn":43,"lease_ttl_ms":60000}"#),
        Some(tok),
    );
    assert_eq!(st, 200, "reload failed: {rel}");
    assert_eq!(rel["generation_id"], 1);
    assert_eq!(rel["pg_lsn"], 43);

    shutdown.store(true, Ordering::Release);
    srv.join().unwrap();
    let _ = std::fs::remove_dir_all(&base);
}

#[test]
fn l0_catalog_upsert_and_full_hit_hydration_zero_fullbuild() {
    let base = std::env::temp_dir().join(format!(
        "dh_tmsd_l0_cat_hydrate_{}_{}",
        std::process::id(),
        std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .unwrap()
            .as_nanos()
    ));
    let _ = std::fs::remove_dir_all(&base);
    let db_root = base.join("db");
    let wal_dir = base.join("wal");
    let sock_path = base.join("dh-tmsd.sock");
    let tok = "catalog-hydrate-token";

    let host = Arc::new(
        EngineHost::open_or_init(&db_root, &wal_dir, 1, 60_000, false)
            .expect("open_or_init must succeed"),
    );
    let shutdown = Arc::new(AtomicBool::new(false));
    let sock_clone = sock_path.clone();
    let host_clone = Arc::clone(&host);
    let shut_clone = Arc::clone(&shutdown);
    let srv = std::thread::spawn(move || {
        serve_unix(
            host_clone,
            &sock_clone,
            Some(Arc::new(tok.to_string())),
            shut_clone,
        )
        .unwrap();
    });
    for _ in 0..100 {
        if sock_path.exists() {
            break;
        }
        std::thread::sleep(Duration::from_millis(10));
    }

    let now_s = std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .unwrap()
        .as_secs() as u32;
    let base_checked_at = now_s - 300;
    let h_base = "aa".repeat(20);
    let h_dht_zero = "bb".repeat(20);
    let h_l0 = "cc".repeat(20);

    // Build initial generation with 1 catalog entity + 2 docs (one tracker-authoritative with episodes_json/release_group, one DHT bloom-zero).
    let ndjson = format!(
        concat!(
            r#"{{"kind":"header","pg_lsn":10,"lease_ttl_ms":60000,"pg_lsn_text":"0/A"}}"#,
            "\n",
            r#"{{"kind":"catalog","entity_id":1,"content_type":2,"source":"tmdb","id":"1399","title":"Fictional Thrones","year":2011,"alt_identifiers":[["imdb","tt0944947"]]}}"#,
            "\n",
            r#"{{"kind":"doc","info_hash_v1":"{h_base}","name":"Fictional.Thrones.Special.Release.1080p.WEB-DL-NTb","size_bytes":4000000000,"content_type":2,"entity_id":1,"year":2011,"published_epoch":{now},"created_epoch":{now},"authoritative_policy":true,"pub_approved":true,"seeders":42,"leechers":5,"episodes_json":"{{\"2\":{{\"4\":{{}}}}}}","release_group":"NTb","seeders_authoritative":true,"tracker_checked_at":{checked}}}"#,
            "\n",
            r#"{{"kind":"doc","info_hash_v1":"{h_dht_zero}","name":"Fictional.Thrones.Fresh.DHT.1080p.WEB-DL-FLUX","size_bytes":3500000000,"content_type":2,"entity_id":1,"year":2011,"published_epoch":{now},"created_epoch":{now},"authoritative_policy":true,"pub_approved":true,"seeders":0,"leechers":0,"episodes_json":"{{\"2\":{{\"5\":{{}}}}}}","release_group":"FLUX","seeders_authoritative":false,"tracker_checked_at":0}}"#,
            "\n"
        ),
        h_base = h_base,
        h_dht_zero = h_dht_zero,
        now = now_s,
        checked = base_checked_at,
    );
    let (st, built) = unix_req(
        &sock_path,
        "POST",
        "/v1/generation/build",
        Some(&ndjson),
        Some(tok),
    );
    assert_eq!(st, 200, "build failed: {built}");
    let gen_id = built["generation_id"].as_u64().unwrap();

    // 1. Verify base doc indexed episodes_json (S02E04 NOT in release name!) and hydrated all fields!
    let (st, lu_base) = unix_req(
        &sock_path,
        "POST",
        "/v1/lookup",
        Some(
            r#"{"content_type":2,"content_source":"imdb","content_id":"tt0944947","season":2,"episode":4,"tier":"pub"}"#,
        ),
        Some(tok),
    );
    assert_eq!(st, 200, "lookup base failed: {lu_base}");
    assert_eq!(lu_base["entity_found"], true);
    let linked = lu_base["linked"].as_array().unwrap();
    assert_eq!(linked.len(), 1);
    assert_eq!(linked[0]["info_hash_v1"], h_base);
    assert_eq!(linked[0]["content_source"], "tmdb");
    assert_eq!(linked[0]["content_id"], "1399");
    assert_eq!(linked[0]["content_title"], "Fictional Thrones");
    assert_eq!(linked[0]["episodes_json"], r#"{"2":{"4":{}}}"#);
    assert_eq!(linked[0]["release_group"], "NTb");
    assert_eq!(linked[0]["seeders_authoritative"], true);
    assert_eq!(linked[0]["tracker_checked_at"], base_checked_at);

    // 1b. Verify non-authoritative DHT bloom-zero doc preserves seeders_authoritative=false, tracker_checked_at=0!
    let (st, lu_dht) = unix_req(
        &sock_path,
        "POST",
        "/v1/lookup",
        Some(
            r#"{"content_type":2,"content_source":"tmdb","content_id":"1399","season":2,"episode":5,"tier":"pub"}"#,
        ),
        Some(tok),
    );
    assert_eq!(st, 200);
    let dht_linked = lu_dht["linked"].as_array().unwrap();
    assert_eq!(dht_linked.len(), 1);
    assert_eq!(dht_linked[0]["info_hash_v1"], h_dht_zero);
    assert_eq!(dht_linked[0]["seeders"], 0);
    assert_eq!(dht_linked[0]["seeders_authoritative"], false);
    assert_eq!(dht_linked[0]["tracker_checked_at"], 0);

    // 2. Unauthenticated /v1/catalog/upsert rejected with 401!
    let (st, _) = unix_req(
        &sock_path,
        "POST",
        "/v1/catalog/upsert",
        Some(r#"{"content_type":2,"source":"tmdb","id":"9999","title":"Unauth"}"#),
        None,
    );
    assert_eq!(st, 401);

    // 3. Upsert a brand-new TV catalog entity via /v1/catalog/upsert (with tvdb + imdb alt IDs) -> monotonic entity_id > 1!
    let (st, cat_resp) = unix_req(
        &sock_path,
        "POST",
        "/v1/catalog/upsert",
        Some(
            r#"{"content_type":2,"source":"tmdb","id":"9001","title":"Brand New Series","original_title":"Brand New Series","release_year":2026,"alt_identifiers":[{"source":"tvdb","id":"445566"},{"source":"imdb","id":"tt7654321"}]}"#,
        ),
        Some(tok),
    );
    assert_eq!(st, 200, "catalog upsert failed: {cat_resp}");
    let new_eid = cat_resp["entity_id"].as_u64().unwrap();
    assert!(
        new_eid >= 2,
        "new entity_id must be above mmap catalog len: {new_eid}"
    );

    // 4. Insert a live L0 torrent linked to new_eid with episodes_json S04E07 + release_group + tracker_checked_at!
    let l0_checked = now_s - 60;
    let l0_req = format!(
        r#"{{"docs":[{{"info_hash_v1":"{h_l0}","name":"Brand.New.Series.Cut.2160p.WEB-DL","size_bytes":6000000000,"content_type":2,"resolution":8,"entity_id":{eid},"year":2026,"published_epoch":{now},"created_epoch":{now},"episodes_json":"{{\"4\":{{\"7\":{{}}}}}}","release_group":"FLUX","seeders_authoritative":true,"tracker_checked_at":{chk}}}],"sync":true}}"#,
        h_l0 = h_l0,
        eid = new_eid,
        now = now_s,
        chk = l0_checked,
    );
    let (st, l0_resp) = unix_req(
        &sock_path,
        "POST",
        "/v1/l0/upsert",
        Some(&l0_req),
        Some(tok),
    );
    assert_eq!(st, 200, "l0 upsert failed: {l0_resp}");
    let dyn_doc_id = l0_resp["doc_ids"][0].as_u64().unwrap();
    let grant = format!(
        r#"{{"ops":[{{"op":"grant_base","doc_id":{dyn_doc_id}}},{{"op":"grant_pub","doc_id":{dyn_doc_id}}}],"pg_lsn":11,"sync":true,"rebuild_snapshot":true}}"#
    );
    let (st, _) = unix_req(
        &sock_path,
        "POST",
        "/v1/policy/batch",
        Some(&grant),
        Some(tok),
    );
    assert_eq!(st, 200);

    // 5. Immediately searchable by tmdb, tvdb, AND imdb (with season=4, episode=7 from episodes_json!) with ZERO FullBuild!
    for (src, id) in [("tmdb", "9001"), ("tvdb", "445566"), ("imdb", "tt7654321")] {
        let q = format!(
            r#"{{"content_type":2,"content_source":"{src}","content_id":"{id}","season":4,"episode":7,"tier":"pub"}}"#
        );
        let (st, lu) = unix_req(&sock_path, "POST", "/v1/lookup", Some(&q), Some(tok));
        assert_eq!(st, 200, "lookup {src}:{id} failed: {lu}");
        assert_eq!(lu["entity_found"], true, "entity_found for {src}:{id}");
        let hits = lu["linked"].as_array().unwrap();
        assert_eq!(hits.len(), 1, "expected 1 hit for {src}:{id}, got {lu}");
        assert_eq!(hits[0]["info_hash_v1"], h_l0);
        assert_eq!(hits[0]["content_source"], "tmdb");
        assert_eq!(hits[0]["content_id"], "9001");
        assert_eq!(hits[0]["content_title"], "Brand New Series");
        assert_eq!(hits[0]["year"], 2026);
        assert_eq!(hits[0]["episodes_json"], r#"{"4":{"7":{}}}"#);
        assert_eq!(hits[0]["release_group"], "FLUX");
        assert_eq!(hits[0]["seeders_authoritative"], true);
        assert_eq!(hits[0]["tracker_checked_at"], l0_checked);
        assert_eq!(hits[0]["alt_identifiers"].as_array().unwrap().len(), 2);
    }

    // 6. Updating existing mmap entity 1 with a new tvdb alt ID reuses entity_id=1 and makes base docs searchable by tvdb!
    let (st, upd_resp) = unix_req(
        &sock_path,
        "POST",
        "/v1/catalog/upsert",
        Some(
            r#"{"content_type":2,"source":"tmdb","id":"1399","title":"Fictional Thrones","release_year":2011,"alt_identifiers":[{"source":"imdb","id":"tt0944947"},{"source":"tvdb","id":"121361"}]}"#,
        ),
        Some(tok),
    );
    assert_eq!(st, 200, "update existing entity failed: {upd_resp}");
    assert_eq!(upd_resp["entity_id"], 1);
    let (st, lu_tvdb) = unix_req(
        &sock_path,
        "POST",
        "/v1/lookup",
        Some(r#"{"content_type":2,"content_source":"tvdb","content_id":"121361","tier":"pub"}"#),
        Some(tok),
    );
    assert_eq!(st, 200);
    assert_eq!(lu_tvdb["entity_found"], true);
    assert_eq!(lu_tvdb["linked"].as_array().unwrap().len(), 2);

    // Generation ID NEVER incremented (ZERO FullBuild)!
    let (st, health) = unix_req(&sock_path, "GET", "/v1/health", None, None);
    assert_eq!(st, 200);
    assert_eq!(health["generation_id"], gen_id);

    shutdown.store(true, Ordering::Release);
    srv.join().unwrap();
    let _ = std::fs::remove_dir_all(&base);
}

#[test]
fn test_swarm_auth_wal_catalog_wal_truncation_and_l0_title_term_replay() {
    use dh_tmsd::engine::{
        CatalogAltIdentifier, CatalogUpsertRequest, DaemonEngine, L0UpsertItem, L0UpsertRequest,
        LookupRequest, SearchRequest, SwarmUpdateItem, SwarmUpdateRequest,
    };
    use std::io::Write;

    let base = std::env::temp_dir().join(format!("dhtms_restart_wal_{}", std::process::id()));
    let _ = std::fs::remove_dir_all(&base);
    let db_root = base.join("db");
    let wal_dir = base.join("wal");
    std::fs::create_dir_all(&db_root).unwrap();
    std::fs::create_dir_all(&wal_dir).unwrap();

    let host = EngineHost::open_or_init(&db_root, &wal_dir, 1, 60_000, false)
        .expect("open_or_init must succeed");

    let now_s = std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .unwrap()
        .as_secs() as u32;
    let h_base = "1a".repeat(20);
    let h_l0 = "2b".repeat(20);

    let ndjson = format!(
        concat!(
            r#"{{"kind":"header","pg_lsn":10,"lease_ttl_ms":60000,"pg_lsn_text":"0/A"}}"#,
            "\n",
            r#"{{"kind":"catalog","entity_id":1,"content_type":2,"source":"tmdb","id":"1399","title":"Fictional Thrones","year":2011,"alt_identifiers":[["imdb","tt0944947"]]}}"#,
            "\n",
            r#"{{"kind":"doc","info_hash_v1":"{h_base}","name":"Fictional.Thrones.S01E01.1080p.WEB-DL","size_bytes":2000000000,"content_type":2,"entity_id":1,"year":2011,"published_epoch":{now},"created_epoch":{now},"authoritative_policy":true,"pub_approved":true,"seeders":0,"leechers":0,"seeders_authoritative":false,"tracker_checked_at":0}}"#,
            "\n"
        ),
        h_base = h_base,
        now = now_s,
    );
    let built = host
        .build_and_swap(std::io::Cursor::new(ndjson.as_bytes()))
        .expect("build_and_swap");
    let gen_id = built.generation_id;
    let gen_wal_dir = wal_dir.join(format!("gen-{gen_id:016x}"));

    {
        let eng = host.load();

        // 1. NIT1: content_type=0 upsert for existing mmap TV entity (ct=2) reuses entity_id=1.
        let input = || CatalogUpsertRequest {
            content_type: 0,
            source: "tmdb".into(),
            id: "1399".into(),
            title: "Fictional Thrones".into(),
            original_title: String::new(),
            release_year: 2011,
            adult: false,
            alt_identifiers: vec![
                CatalogAltIdentifier {
                    source: "imdb".into(),
                    id: "tt0944947".into(),
                },
                CatalogAltIdentifier {
                    source: "tvdb".into(),
                    id: "121361".into(),
                },
            ],
        };
        let upd = eng.handle_catalog_upsert(input()).unwrap();
        let size = || {
            std::fs::metadata(gen_wal_dir.join("catalog_l0.wal"))
                .unwrap()
                .len()
        };
        let written = size();
        let mut repeated = input();
        repeated.alt_identifiers.reverse();
        assert_eq!(
            eng.handle_catalog_upsert(repeated).unwrap().entity_id,
            upd.entity_id
        );
        assert_eq!(
            size(),
            written,
            "overlapping deltas should not append the same catalog row"
        );
        let mut revised = input();
        revised.alt_identifiers[1].id = "121362".into();
        assert_eq!(
            eng.handle_catalog_upsert(revised).unwrap().entity_id,
            upd.entity_id
        );
        assert!(size() > written);
        assert!(eng.find_by_alt_id(2, "tvdb", "121361").unwrap().is_empty());
        assert_eq!(
            eng.find_by_alt_id(2, "tvdb", "121362").unwrap()[0].entity_id,
            upd.entity_id
        );
        assert_eq!(
            upd.entity_id, 1,
            "ct=0 must probe mmap 1u8/2u8 and reuse entity_id=1"
        );

        // 2. B4: Set authoritative tracker verdict via handle_swarm_update, then send a
        //    partial update with seeders_authoritative=None -> must preserve true!
        let checked_1 = now_s - 120;
        let checked_2 = now_s - 30;
        eng.handle_swarm_update(SwarmUpdateRequest {
            updates: vec![SwarmUpdateItem {
                doc_id: Some(0),
                info_hash: None,
                seeders: Some(18),
                leechers: Some(3),
                checked_epoch_min: checked_1 / 60,
                tracker_id: 1,
                seeders_authoritative: Some(true),
                tracker_checked_at: Some(checked_1),
            }],
            sync: true,
        })
        .expect("swarm update 1");
        eng.handle_swarm_update(SwarmUpdateRequest {
            updates: vec![SwarmUpdateItem {
                doc_id: Some(0),
                info_hash: None,
                seeders: Some(21),
                leechers: Some(4),
                checked_epoch_min: checked_2 / 60,
                tracker_id: 1,
                seeders_authoritative: None,
                tracker_checked_at: Some(checked_2),
            }],
            sync: true,
        })
        .expect("swarm update 2 partial");

        // 3. SF6: Upsert a new L0 catalog entity with distinctive title + original_title,
        //    and link an L0 doc whose release name does NOT contain those words.
        let cat = eng
            .handle_catalog_upsert(CatalogUpsertRequest {
                content_type: 2,
                source: "tmdb".into(),
                id: "95479".into(),
                title: "Severance".into(),
                original_title: "Lumon Chronicles".into(),
                release_year: 2022,
                adult: false,
                alt_identifiers: vec![CatalogAltIdentifier {
                    source: "tvdb".into(),
                    id: "371980".into(),
                }],
            })
            .expect("catalog upsert new");
        assert!(cat.entity_id >= 2);

        let l0_resp = eng
            .handle_l0_upsert(L0UpsertRequest {
                docs: vec![L0UpsertItem {
                    doc_id: None,
                    info_hash_v1: Some(h_l0.clone()),
                    info_hash_v2: None,
                    name: "Screener.Cut.2026.1080p.WEB-DL".into(),
                    size_bytes: 3_000_000_000,
                    content_type: 2,
                    resolution: 3,
                    is_anime: false,
                    is_3d: false,
                    video_3d: 0,
                    video_source: 0,
                    video_codec: 0,
                    entity_id: cat.entity_id,
                    year: 2026,
                    published_epoch: now_s,
                    created_epoch: now_s,
                    files_count: 1,
                    file_paths: Vec::new(),
                    files: Vec::new(),
                    episodes_json: None,
                    release_group: Some("FLUX".into()),
                    seeders_authoritative: false,
                    tracker_checked_at: 0,
                }],
                sync: true,
            })
            .expect("l0 upsert");
        let dyn_id = l0_resp.doc_ids[0];
        let grant_body = format!(
            r#"{{"ops":[{{"op":"grant_base","doc_id":{dyn_id}}},{{"op":"grant_pub","doc_id":{dyn_id}}}],"pg_lsn":11,"sync":true,"rebuild_snapshot":true}}"#
        );
        eng.handle_policy_batch(grant_body.as_bytes())
            .expect("grant policy");
    }
    drop(host);

    // 4. Simulate partial trailing crash writes on BOTH catalog_l0.wal (SF2) and swarm_auth.wal (B4).
    for wal_name in ["catalog_l0.wal", "swarm_auth.wal"] {
        let mut f = std::fs::OpenOptions::new()
            .append(true)
            .open(gen_wal_dir.join(wal_name))
            .unwrap();
        f.write_all(br#"{"doc_id":999,"truncated_crash"#).unwrap();
        f.flush().unwrap();
    }

    // 5. Reopen DaemonEngine from disk (simulating daemon restart!).
    let reopened = DaemonEngine::open(&db_root, &wal_dir, 12, 60_000)
        .expect("reopen DaemonEngine after crash-truncated WALs");

    // Verify B4: seeders_authoritative=true and tracker_checked_at survived restart AND partial update!
    let lu = reopened
        .handle_lookup(LookupRequest {
            linked_only: false,
            entity_id: 0,
            content_type: 2,
            content_source: "tmdb".into(),
            content_id: "1399".into(),
            titles: Vec::new(),
            year: 0,
            season: None,
            episode: None,
            tier: "pub".into(),
            limit: 10,
            include_files: false,
            require_v1: false,
            now_epoch: None,
        })
        .expect("lookup after restart");
    assert_eq!(lu.linked.len(), 1);
    assert_eq!(lu.linked[0].info_hash_v1.as_deref(), Some(h_base.as_str()));
    assert_eq!(lu.linked[0].seeders, Some(21));
    assert!(
        lu.linked[0].seeders_authoritative,
        "seeders_authoritative=true must survive restart and partial swarm update"
    );
    assert_eq!(
        lu.linked[0].tracker_checked_at,
        now_s - 30,
        "tracker_checked_at must survive restart"
    );

    // Verify SF6: replayed L0 doc is still searchable by catalog title AND original_title!
    for q in ["severance", "lumon chronicles"] {
        let sr = reopened
            .handle_search(SearchRequest {
                query: q.into(),
                mode: "and".into(),
                tier: "pub".into(),
                limit: 10,
                tv_season: None,
                tv_episode: None,
                include_facets: false,
                include_files: false,
                any_clauses: Vec::new(),
                min_seeders: None,
                require_v1: false,
                now_epoch: None,
            })
            .expect("search replayed l0 by catalog title");
        assert_eq!(
            sr.docs.len(),
            1,
            "replayed L0 doc must remain searchable by catalog term '{q}' after restart"
        );
        assert_eq!(sr.docs[0].info_hash_v1.as_deref(), Some(h_l0.as_str()));
    }

    // Verify SF2 + B4 truncation recovery: subsequent appends after reopen MUST NOT glue onto
    // the truncated crash bytes and MUST survive a second restart!
    let cat2 = reopened
        .handle_catalog_upsert(CatalogUpsertRequest {
            content_type: 1,
            source: "tmdb".into(),
            id: "77777".into(),
            title: "Post Crash Movie".into(),
            original_title: String::new(),
            release_year: 2025,
            adult: false,
            alt_identifiers: vec![CatalogAltIdentifier {
                source: "imdb".into(),
                id: "tt7777700".into(),
            }],
        })
        .expect("post-truncation catalog upsert");
    reopened
        .handle_swarm_update(SwarmUpdateRequest {
            updates: vec![SwarmUpdateItem {
                doc_id: Some(0),
                info_hash: None,
                seeders: Some(25),
                leechers: Some(5),
                checked_epoch_min: now_s / 60,
                tracker_id: 1,
                seeders_authoritative: Some(true),
                tracker_checked_at: Some(now_s),
            }],
            sync: true,
        })
        .expect("post-truncation swarm update");
    drop(reopened);

    let reopened2 =
        DaemonEngine::open(&db_root, &wal_dir, 13, 60_000).expect("second reopen must succeed");
    assert!(
        reopened2
            .find_by_canonical(1, "tmdb", "77777")
            .unwrap()
            .is_some_and(|r| r.entity_id == cat2.entity_id),
        "catalog upsert appended after crash-line truncation must survive next restart"
    );
    let lu2 = reopened2
        .handle_lookup(LookupRequest {
            linked_only: false,
            entity_id: 0,
            content_type: 2,
            content_source: "tmdb".into(),
            content_id: "1399".into(),
            titles: Vec::new(),
            year: 0,
            season: None,
            episode: None,
            tier: "pub".into(),
            limit: 10,
            include_files: false,
            require_v1: false,
            now_epoch: None,
        })
        .expect("lookup after second restart");
    assert_eq!(lu2.linked[0].tracker_checked_at, now_s);

    // An explicit DHT fallback replaces an authoritative reading. A late
    // tracker update must not reinstate stale counts or their authority.
    let applied = reopened2
        .handle_swarm_update(SwarmUpdateRequest {
            sync: true,
            updates: vec![
                SwarmUpdateItem {
                    doc_id: Some(0),
                    info_hash: None,
                    seeders: Some(7),
                    leechers: Some(1),
                    checked_epoch_min: 0,
                    tracker_id: 0,
                    seeders_authoritative: Some(false),
                    tracker_checked_at: Some(0),
                },
                SwarmUpdateItem {
                    doc_id: Some(0),
                    info_hash: None,
                    seeders: Some(88),
                    leechers: Some(2),
                    checked_epoch_min: now_s / 60 - 1,
                    tracker_id: 1,
                    seeders_authoritative: Some(true),
                    tracker_checked_at: Some(now_s - 60),
                },
            ],
        })
        .unwrap();
    assert_eq!(applied.applied, 1);
    drop(reopened2);
    let replay = DaemonEngine::open(&db_root, &wal_dir, 14, 60_000).unwrap();
    let req: LookupRequest = serde_json::from_value(serde_json::json!({
        "content_type":2, "content_source":"tvdb", "content_id":"121362", "tier":"pub", "linked_only":true
    })).unwrap();
    let hit = &replay.handle_lookup(req).unwrap().linked[0];
    assert_eq!(hit.seeders, Some(7));
    assert_eq!(hit.leechers, Some(1));
    assert_eq!(hit.tracker_checked_at, 0);
    assert!(!hit.seeders_authoritative);

    let _ = std::fs::remove_dir_all(&base);
}

#[test]
fn ambiguous_alt_id_lookup_returns_all_verified_entities_and_dedups() {
    use dh_tmsd::engine::{
        CatalogAltIdentifier, CatalogUpsertRequest, L0UpsertItem, L0UpsertRequest, LookupRequest,
    };
    let base = std::env::temp_dir().join(format!(
        "dh_tmsd_ambig_alt_{}_{}",
        std::process::id(),
        std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .unwrap()
            .as_nanos()
    ));
    let _ = std::fs::remove_dir_all(&base);
    let db_root = base.join("db");
    let wal_dir = base.join("wal");
    std::fs::create_dir_all(&db_root).unwrap();
    std::fs::create_dir_all(&wal_dir).unwrap();

    let h_a1 = "1111111111111111111111111111111111111101";
    let h_b1 = "1111111111111111111111111111111111111102";
    let h_b2 = "1111111111111111111111111111111111111103";
    let h_l0 = "1111111111111111111111111111111111111104";

    let ndjson = format!(
        concat!(
            "{{\"kind\":\"header\",\"pg_lsn\":16,\"lease_ttl_ms\":60000,\"pg_lsn_text\":\"0/10\"}}\n",
            "{{\"kind\":\"catalog\",\"entity_id\":1,\"content_type\":2,\"source\":\"tmdb\",\"id\":\"1001\",\"title\":\"Shared Show Alpha\",\"year\":2022,\"alt_identifiers\":[[\"imdb\",\"tt9000001\"],[\"tvdb\",\"550001\"]]}}\n",
            "{{\"kind\":\"catalog\",\"entity_id\":2,\"content_type\":2,\"source\":\"tmdb\",\"id\":\"1002\",\"title\":\"Shared Show Beta\",\"year\":2022,\"alt_identifiers\":[[\"imdb\",\"tt9000001\"],[\"tvdb\",\"550001\"]]}}\n",
            "{{\"kind\":\"catalog\",\"entity_id\":3,\"content_type\":1,\"source\":\"tmdb\",\"id\":\"2001\",\"title\":\"Shared Movie\",\"year\":2022,\"alt_identifiers\":[[\"imdb\",\"tt9000001\"]]}}\n",
            "{{\"kind\":\"doc\",\"info_hash_v1\":\"{h_a1}\",\"name\":\"Shared.Show.Alpha.S01E02.1080p.WEB-DL\",\"content_type\":2,\"entity_id\":1,\"year\":2022,\"published_epoch\":1700000100,\"created_epoch\":1700000100,\"pub_approved\":true,\"episodes_json\":\"{{\\\"1\\\":[2]}}\"}}\n",
            "{{\"kind\":\"doc\",\"info_hash_v1\":\"{h_b1}\",\"name\":\"Shared.Show.Beta.S01E02.2160p.WEB-DL\",\"content_type\":2,\"entity_id\":2,\"year\":2022,\"published_epoch\":1700000300,\"created_epoch\":1700000300,\"pub_approved\":true,\"episodes_json\":\"{{\\\"1\\\":[2]}}\"}}\n",
            "{{\"kind\":\"doc\",\"info_hash_v1\":\"{h_b2}\",\"name\":\"Shared.Movie.2022.1080p.BluRay\",\"content_type\":1,\"entity_id\":3,\"year\":2022,\"published_epoch\":1700000200,\"created_epoch\":1700000200,\"pub_approved\":true}}\n"
        ),
        h_a1 = h_a1,
        h_b1 = h_b1,
        h_b2 = h_b2,
    );

    let host = EngineHost::open_or_init(&db_root, &wal_dir, 1, 60_000, false).unwrap();
    host.build_and_swap(std::io::Cursor::new(ndjson)).unwrap();
    let eng = host.load();

    // Add a live L0 entity and doc sharing the same TVDB/IMDb ID.
    let l0_cat = eng
        .handle_catalog_upsert(CatalogUpsertRequest {
            content_type: 2,
            source: "tmdb".into(),
            id: "1003".into(),
            title: "Shared Show Gamma".into(),
            original_title: String::new(),
            release_year: 2022,
            adult: false,
            alt_identifiers: vec![
                CatalogAltIdentifier {
                    source: "imdb".into(),
                    id: "tt9000001".into(),
                },
                CatalogAltIdentifier {
                    source: "tvdb".into(),
                    id: "550001".into(),
                },
            ],
        })
        .unwrap();
    let l0_resp = eng
        .handle_l0_upsert(L0UpsertRequest {
            sync: true,
            docs: vec![L0UpsertItem {
                doc_id: None,
                info_hash_v1: Some(h_l0.into()),
                info_hash_v2: None,
                name: "Shared.Show.Gamma.S01E02.1080p.WEB-DL".into(),
                size_bytes: 2_000_000_000,
                content_type: 2,
                entity_id: l0_cat.entity_id,
                year: 2022,
                published_epoch: 1700000400,
                created_epoch: 1700000400,
                resolution: 3,
                is_anime: false,
                is_3d: false,
                video_3d: 0,
                video_source: 0,
                video_codec: 0,
                files_count: 1,
                file_paths: Vec::new(),
                files: Vec::new(),
                episodes_json: Some("{\"1\":[2]}".into()),
                release_group: None,
                seeders_authoritative: true,
                tracker_checked_at: 1700000400,
            }],
        })
        .unwrap();
    let dyn_id = l0_resp.doc_ids[0];
    let grant_body = format!(
        r#"{{"ops":[{{"op":"grant_base","doc_id":{dyn_id}}},{{"op":"grant_pub","doc_id":{dyn_id}}}],"pg_lsn":11,"sync":true,"rebuild_snapshot":true}}"#
    );
    eng.handle_policy_batch(grant_body.as_bytes()).unwrap();

    // TVDB lookup with season+episode must find all 3 TV entities (base entity 1, base entity 2, L0 entity 3)
    // ordered newest-first before pagination.
    let tv_lu = eng
        .handle_lookup(LookupRequest {
            linked_only: true,
            entity_id: 0,
            content_type: 2,
            content_source: "tvdb".into(),
            content_id: "550001".into(),
            titles: Vec::new(),
            year: 0,
            season: Some(1),
            episode: Some(2),
            tier: "pub".into(),
            limit: 10,
            include_files: false,
            require_v1: true,
            now_epoch: None,
        })
        .unwrap();
    assert!(tv_lu.entity_found);
    let tv_hashes: Vec<&str> = tv_lu
        .linked
        .iter()
        .filter_map(|h| h.info_hash_v1.as_deref())
        .collect();
    assert_eq!(tv_hashes, vec![h_l0, h_b1, h_a1]);

    // Limit=2 must take the 2 newest across ALL matching entities, not just the first entity.
    let tv_lu_paged = eng
        .handle_lookup(LookupRequest {
            linked_only: true,
            entity_id: 0,
            content_type: 2,
            content_source: "tvdb".into(),
            content_id: "550001".into(),
            titles: Vec::new(),
            year: 0,
            season: Some(1),
            episode: Some(2),
            tier: "pub".into(),
            limit: 2,
            include_files: false,
            require_v1: true,
            now_epoch: None,
        })
        .unwrap();
    let paged_hashes: Vec<&str> = tv_lu_paged
        .linked
        .iter()
        .filter_map(|h| h.info_hash_v1.as_deref())
        .collect();
    assert_eq!(paged_hashes, vec![h_l0, h_b1]);

    // Type-agnostic IMDb lookup (content_type=0) must merge both movie (ct=1) and TV (ct=2) entities.
    let all_lu = eng
        .handle_lookup(LookupRequest {
            linked_only: true,
            entity_id: 0,
            content_type: 0,
            content_source: "imdb".into(),
            content_id: "tt9000001".into(),
            titles: Vec::new(),
            year: 0,
            season: None,
            episode: None,
            tier: "pub".into(),
            limit: 10,
            include_files: false,
            require_v1: true,
            now_epoch: None,
        })
        .unwrap();
    assert!(all_lu.entity_found);
    let all_hashes: Vec<&str> = all_lu
        .linked
        .iter()
        .filter_map(|h| h.info_hash_v1.as_deref())
        .collect();
    assert_eq!(all_hashes, vec![h_l0, h_b1, h_b2, h_a1]);

    // Type-agnostic lookup (content_type=0) must also resolve non-movie/TV types (e.g. music ct=3)
    // and mixed-year ambiguous movies must preserve matched years on unlinked fallback.
    let base2 = std::env::temp_dir().join(format!(
        "dh_tmsd_ct_mixed_year_{}_{}",
        std::process::id(),
        std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .unwrap()
            .as_nanos()
    ));
    let _ = std::fs::remove_dir_all(&base2);
    let db2 = base2.join("db");
    let wal2 = base2.join("wal");
    std::fs::create_dir_all(&db2).unwrap();
    std::fs::create_dir_all(&wal2).unwrap();

    let h_music = "2222222222222222222222222222222222222201";
    let h_unlinked_ok = "2222222222222222222222222222222222222202";
    let h_unlinked_wrong_yr = "2222222222222222222222222222222222222203";
    let h_unlinked_cross_pair = "2222222222222222222222222222222222222204";
    let h_unlinked_yearless_meta_wrong = "2222222222222222222222222222222222222205";
    let ndjson2 = format!(
        concat!(
            "{{\"kind\":\"header\",\"pg_lsn\":16,\"lease_ttl_ms\":60000,\"pg_lsn_text\":\"0/10\"}}\n",
            "{{\"kind\":\"catalog\",\"entity_id\":1,\"content_type\":3,\"source\":\"musicbrainz\",\"id\":\"mb-1\",\"title\":\"Synth Album\",\"year\":2021,\"alt_identifiers\":[[\"discogs\",\"dg-99\"]]}}\n",
            "{{\"kind\":\"catalog\",\"entity_id\":2,\"content_type\":1,\"source\":\"tmdb\",\"id\":\"501\",\"title\":\"Alpha Echo\",\"year\":1995,\"alt_identifiers\":[[\"imdb\",\"tt8880001\"]]}}\n",
            "{{\"kind\":\"catalog\",\"entity_id\":3,\"content_type\":1,\"source\":\"tmdb\",\"id\":\"502\",\"title\":\"Beta Horizon\",\"year\":2024,\"alt_identifiers\":[[\"imdb\",\"tt8880001\"]]}}\n",
            "{{\"kind\":\"doc\",\"info_hash_v1\":\"{h_music}\",\"name\":\"Synth.Album.2021.FLAC\",\"content_type\":3,\"entity_id\":1,\"year\":2021,\"published_epoch\":1700000100,\"created_epoch\":1700000100,\"pub_approved\":true}}\n",
            "{{\"kind\":\"doc\",\"info_hash_v1\":\"{h_unlinked_ok}\",\"name\":\"Beta.Horizon.2024.1080p.WEB-DL\",\"content_type\":1,\"entity_id\":0,\"year\":2024,\"published_epoch\":1700000200,\"created_epoch\":1700000200,\"pub_approved\":true}}\n",
            "{{\"kind\":\"doc\",\"info_hash_v1\":\"{h_unlinked_wrong_yr}\",\"name\":\"Beta.Horizon.2010.1080p.BluRay\",\"content_type\":1,\"entity_id\":0,\"year\":2010,\"published_epoch\":1700000300,\"created_epoch\":1700000300,\"pub_approved\":true}}\n",
            "{{\"kind\":\"doc\",\"info_hash_v1\":\"{h_unlinked_cross_pair}\",\"name\":\"Alpha.Echo.2024.1080p.WEB-DL\",\"content_type\":1,\"entity_id\":0,\"year\":2024,\"published_epoch\":1700000400,\"created_epoch\":1700000400,\"pub_approved\":true}}\n",
            "{{\"kind\":\"doc\",\"info_hash_v1\":\"{h_unlinked_yearless_meta_wrong}\",\"name\":\"Alpha.Echo.1080p.WEB-DL\",\"content_type\":1,\"entity_id\":0,\"year\":2024,\"published_epoch\":1700000500,\"created_epoch\":1700000500,\"pub_approved\":true}}\n"
        ),
        h_music = h_music,
        h_unlinked_ok = h_unlinked_ok,
        h_unlinked_wrong_yr = h_unlinked_wrong_yr,
        h_unlinked_cross_pair = h_unlinked_cross_pair,
        h_unlinked_yearless_meta_wrong = h_unlinked_yearless_meta_wrong,
    );
    let host2 = EngineHost::open_or_init(&db2, &wal2, 1, 60_000, false).unwrap();
    host2.build_and_swap(std::io::Cursor::new(ndjson2)).unwrap();
    let eng2 = host2.load();

    let music_lu = eng2
        .handle_lookup(LookupRequest {
            linked_only: true,
            entity_id: 0,
            content_type: 0,
            content_source: "discogs".into(),
            content_id: "dg-99".into(),
            titles: Vec::new(),
            year: 0,
            season: None,
            episode: None,
            tier: "pub".into(),
            limit: 10,
            include_files: false,
            require_v1: true,
            now_epoch: None,
        })
        .unwrap();
    assert!(music_lu.entity_found);
    assert_eq!(music_lu.linked.len(), 1);
    assert_eq!(music_lu.linked[0].info_hash_v1.as_deref(), Some(h_music));

    let mixed_yr_lu = eng2
        .handle_lookup(LookupRequest {
            linked_only: false,
            entity_id: 0,
            content_type: 1,
            content_source: "imdb".into(),
            content_id: "tt8880001".into(),
            titles: Vec::new(),
            year: 0,
            season: None,
            episode: None,
            tier: "pub".into(),
            limit: 10,
            include_files: false,
            require_v1: true,
            now_epoch: None,
        })
        .unwrap();
    let unlinked_hashes: Vec<&str> = mixed_yr_lu
        .unlinked
        .iter()
        .filter_map(|h| h.info_hash_v1.as_deref())
        .collect();
    assert_eq!(
        unlinked_hashes,
        vec![h_unlinked_ok],
        "mixed-year ambiguous ID must keep per-entity year guards and reject cross-paired and yearless-meta-mismatch docs"
    );

    // Explicit caller title with article prefix ("The Alpha Echo") and year=0 OR contradicting year=2024
    // against an AMBIGUOUS multi-year IMDb ID must pair strictly with Alpha Echo's resolved year (1995).
    for (explicit_t, req_yr) in [
        ("Alpha Echo", 0u16),
        ("The Alpha Echo", 0u16),
        ("Alpha Echo", 2024u16),
    ] {
        let explicit_title_lu = eng2
            .handle_lookup(LookupRequest {
                linked_only: false,
                entity_id: 0,
                content_type: 1,
                content_source: "imdb".into(),
                content_id: "tt8880001".into(),
                titles: vec![explicit_t.into()],
                year: req_yr,
                season: None,
                episode: None,
                tier: "pub".into(),
                limit: 10,
                include_files: false,
                require_v1: true,
                now_epoch: None,
            })
            .unwrap();
        assert!(
            explicit_title_lu.unlinked.is_empty(),
            "explicit title {explicit_t:?} (year={req_yr}) on ambiguous ID must pair strictly with 1995 and reject 2024 remakes"
        );
    }

    // Requesting year=2024 without explicit titles on ambiguous tt8880001 (Alpha Echo 1995 + Beta Horizon 2024)
    // must NOT overwrite Alpha Echo's 1995 year and admit Alpha.Echo.2024.
    let yr2024_lu = eng2
        .handle_lookup(LookupRequest {
            linked_only: false,
            entity_id: 0,
            content_type: 1,
            content_source: "imdb".into(),
            content_id: "tt8880001".into(),
            titles: Vec::new(),
            year: 2024,
            season: None,
            episode: None,
            tier: "pub".into(),
            limit: 10,
            include_files: false,
            require_v1: true,
            now_epoch: None,
        })
        .unwrap();
    let yr2024_hashes: Vec<&str> = yr2024_lu
        .unlinked
        .iter()
        .filter_map(|h| h.info_hash_v1.as_deref())
        .collect();
    assert_eq!(
        yr2024_hashes,
        vec![h_unlinked_ok],
        "requesting year=2024 must not overwrite Alpha Echo (1995) to admit Alpha.Echo.2024"
    );

    // Verify policy_wal_lsn advances only on synced policy_batch, NEVER on unsynced batches,
    // lease expiry, or /v1/reload after WAL truncation; and expected_min_wal_lsn / expected_generation_id fail closed.
    let before_health = eng2.health();
    assert_eq!(before_health.policy_wal_lsn, 16); // manifest pg_lsn_text "0/10" = 16
    eng2.handle_policy_lease(dh_tmsd::engine::PolicyLeaseRequest {
        pg_lsn: 500,
        ttl_ms: 0,
        expected_generation_id: None,
        expected_min_wal_lsn: None,
    })
    .unwrap();
    let after_expire = eng2.health();
    assert_eq!(after_expire.pg_lsn, 500);
    assert_eq!(
        after_expire.policy_wal_lsn, 16,
        "expire_now_at/lease must NEVER inflate durable policy_wal_lsn"
    );
    // Lease renewal with expected_min_wal_lsn > actual WAL LSN MUST reject atomically and stay expired.
    let lease_rollback_err = eng2.handle_policy_lease(dh_tmsd::engine::PolicyLeaseRequest {
        pg_lsn: 600,
        ttl_ms: 60_000,
        expected_generation_id: Some(after_expire.generation_id),
        expected_min_wal_lsn: Some(250),
    });
    assert!(
        lease_rollback_err.is_err(),
        "lease renewal with regressed policy_wal_lsn must fail closed atomically"
    );
    assert!(!eng2.health().lease_active);
    // Empty policy_batch with failing expected_min_wal_lsn must ALSO reject fail-closed.
    let empty_batch_mismatch = eng2.handle_policy_batch(
        br#"{"ops":[],"pg_lsn":300,"expected_min_wal_lsn":250,"sync":true,"rebuild_snapshot":true}"#,
    );
    assert!(
        empty_batch_mismatch.is_err(),
        "empty policy_batch must still enforce expected_min_wal_lsn precondition"
    );
    // Unsynced batch (sync:false) must NOT advance durable policy_wal_lsn.
    eng2.handle_policy_batch(
        br#"{"ops":[{"op":"revoke","doc_id":0,"reason":"adult"}],"pg_lsn":200,"sync":false,"rebuild_snapshot":true}"#,
    )
    .unwrap();
    assert_eq!(
        eng2.health().policy_wal_lsn,
        16,
        "unsynced policy_batch must not advance durable policy_wal_lsn"
    );
    // Precondition mismatch (expected_min_wal_lsn > actual) MUST reject without advancing WAL.
    let mismatch_err = eng2.handle_policy_batch(
        br#"{"ops":[{"op":"revoke","doc_id":0,"reason":"adult"}],"pg_lsn":300,"expected_min_wal_lsn":250,"sync":true,"rebuild_snapshot":true}"#,
    );
    assert!(
        mismatch_err.is_err(),
        "expected_min_wal_lsn above actual WAL LSN must be rejected to prevent masking WAL rollback"
    );
    assert_eq!(eng2.health().policy_wal_lsn, 16);
    eng2.handle_policy_batch(
        br#"{"ops":[{"op":"revoke","doc_id":0,"reason":"adult"}],"pg_lsn":250,"expected_min_wal_lsn":16,"sync":true,"rebuild_snapshot":true}"#,
    )
    .unwrap();
    let after_batch = eng2.health();
    assert_eq!(
        after_batch.policy_wal_lsn, 250,
        "synced policy_batch must immediately advance policy_wal_lsn even before lease renewal"
    );

    // Truncating policy.wal and invoking /v1/reload MUST NOT inflate policy_wal_lsn via current lease LSN (500).
    let gen_id2 = after_batch.generation_id;
    let wal_file2 = wal2.join(format!("gen-{gen_id2:016x}")).join("policy.wal");
    std::fs::write(&wal_file2, b"").unwrap();
    host2
        .reload(dh_tmsd::engine::ReloadRequest {
            pg_lsn: None,
            lease_ttl_ms: 60_000,
        })
        .unwrap();
    let after_reload = host2.load().health();
    assert_eq!(
        after_reload.policy_wal_lsn, 16,
        "/v1/reload after WAL truncation must report surviving manifest/WAL LSN (16), never inflated lease LSN (500)"
    );
    assert!(
        !after_reload.lease_active,
        "/v1/reload after WAL truncation must keep the governance lease expired fail-closed"
    );
    // A SECOND /v1/reload after WAL truncation must ALSO keep the governance lease expired
    // (remembering the generation's historical high-water WAL LSN).
    host2
        .reload(dh_tmsd::engine::ReloadRequest {
            pg_lsn: None,
            lease_ttl_ms: 60_000,
        })
        .unwrap();
    assert!(
        !host2.load().health().lease_active,
        "repeated /v1/reload after WAL truncation must keep governance lease expired fail-closed"
    );
    // Even an UNGUARDED lease renewal with higher pg_lsn MUST be rejected on a WAL-rollback-poisoned generation.
    let unguarded_revive = host2
        .load()
        .handle_policy_lease(dh_tmsd::engine::PolicyLeaseRequest {
            pg_lsn: 700,
            ttl_ms: 60_000,
            expected_generation_id: None,
            expected_min_wal_lsn: None,
        });
    assert!(
        unguarded_revive.is_err(),
        "rollback-poisoned generation must reject even unguarded lease renewals until rebuilt"
    );
    assert!(!host2.load().health().lease_active);
    // PolicyBatch with wrong expected_generation_id MUST be rejected before touching docs.
    let wrong_gen_err = host2.load().handle_policy_batch(
        br#"{"ops":[{"op":"revoke","doc_id":0,"reason":"adult"}],"pg_lsn":260,"expected_generation_id":999999,"expected_min_wal_lsn":16,"sync":true,"rebuild_snapshot":true}"#,
    );
    assert!(
        wrong_gen_err.is_err(),
        "policy_batch with wrong expected_generation_id must be rejected"
    );
    drop(eng2);
    drop(host2);

    let _ = std::fs::remove_dir_all(&base2);
    let _ = std::fs::remove_dir_all(&base);
}
