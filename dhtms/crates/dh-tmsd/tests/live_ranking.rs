//! Live (L0) documents must be ranked exactly as a built generation ranks them: a document
//! that is only re-sent keeps its score and place, also after the WAL is replayed.

use dh_tmsd::builder::build_generation_from_ndjson;
use dh_tmsd::engine::DaemonEngine;
use serde_json::{json, Value};
use std::path::PathBuf;

const T0: u32 = 1_750_000_000;

struct Store {
    dir: PathBuf,
    eng: Option<DaemonEngine>,
}

impl Store {
    fn build(name: &str, catalog: &[Value], docs: &[Value]) -> Self {
        let dir = std::env::temp_dir().join(format!("dhtms_rank_{name}_{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        let mut ndjson =
            json!({"kind": "header", "pg_lsn": 10, "lease_ttl_ms": 600_000, "pg_lsn_text": "0/A"})
                .to_string();
        for (kind, rows) in [("catalog", catalog), ("doc", docs)] {
            for row in rows {
                let mut row = row.clone();
                row["kind"] = kind.into();
                ndjson.push('\n');
                ndjson.push_str(&row.to_string());
            }
        }
        ndjson.push('\n');
        build_generation_from_ndjson(ndjson.as_bytes(), &dir.join("db"), 1).unwrap();
        let mut store = Self { dir, eng: None };
        store.restart();
        store
    }

    fn restart(&mut self) {
        self.eng = None;
        let (db, wal) = (self.dir.join("db"), self.dir.join("wal"));
        self.eng = Some(DaemonEngine::open(&db, &wal, 10, 600_000).unwrap());
    }

    fn eng(&self) -> &DaemonEngine {
        self.eng.as_ref().unwrap()
    }

    /// Send documents to the live overlay and make them eligible, as the syncer does.
    fn upsert(&self, docs: &[Value]) {
        let req = serde_json::from_value(json!({ "docs": docs })).unwrap();
        let ids = self.eng().handle_l0_upsert(req).unwrap().doc_ids;
        let ops: Vec<Value> = ids
            .iter()
            .map(|id| json!({"op": "grant_base", "doc_id": id}))
            .collect();
        let lsn = self.eng().policy.durable_wal_lsn().max(10) + 1;
        let batch = json!({"ops": ops, "pg_lsn": lsn}).to_string();
        self.eng().handle_policy_batch(batch.as_bytes()).unwrap();
    }

    fn rename_entity(&self, id: &str, title: &str) {
        let req = json!({"content_type": 1, "source": "tmdb", "id": id, "title": title});
        self.eng()
            .handle_catalog_upsert(serde_json::from_value(req).unwrap())
            .unwrap();
    }

    /// Ranked `(info hash, score bits)`.
    fn ranking(&self, query: &str, mode: &str, limit: usize) -> Vec<(String, u32)> {
        let req = json!({"query": query, "mode": mode, "tier": "base", "limit": limit});
        self.eng()
            .handle_search(serde_json::from_value(req).unwrap())
            .unwrap()
            .docs
            .into_iter()
            .map(|d| (d.info_hash_v1.unwrap(), d.score.to_bits()))
            .collect()
    }

    fn rankings(&self, queries: &[&str]) -> Vec<Vec<(String, u32)>> {
        let mut out = Vec::new();
        for q in queries {
            for mode in ["and", "or", "phrase"] {
                for limit in [5, 500] {
                    out.push(self.ranking(q, mode, limit));
                }
            }
        }
        out
    }
}

impl Drop for Store {
    fn drop(&mut self) {
        self.eng = None;
        let _ = std::fs::remove_dir_all(&self.dir);
    }
}

/// An all-zero hash means "no v1 hash", so start at one.
fn hash(j: u32) -> String {
    format!("{:040x}", j + 1)
}

fn doc(j: u32, name: &str) -> Value {
    json!({
        "info_hash_v1": hash(j), "name": name, "size_bytes": 1_000_000, "content_type": 1,
        "published_epoch": T0 + j, "created_epoch": T0 + j
    })
}

fn files(n: u32, name: impl Fn(u32) -> String) -> Value {
    (0..n)
        .map(|i| json!({"path": name(i), "size": 10, "extension": "mkv"}))
        .collect()
}

/// Linked titles in two scripts, repeated tokens, file lists on both sides of every cap.
fn mixed_corpus() -> (Vec<Value>, Vec<Value>) {
    let catalog = vec![
        json!({"entity_id": 1, "content_type": 1, "source": "tmdb", "id": "11",
               "title": "Copper Lantern", "original_title": "Lanterne de Cuivre"}),
        json!({"entity_id": 2, "content_type": 1, "source": "tmdb", "id": "12",
               "title": "Lantern Lantern"}),
    ];
    let mut docs = Vec::new();
    for j in 1..=60 {
        let mut d = match j % 6 {
            0 => doc(j, "Copper.Lantern.2019.1080p.WEB-DL.x264-AAA"),
            1 => doc(j, "Lanterne.de.Cuivre.2019.720p"),
            2 => doc(j, "Lantern of the Very Long Copper Synthetic Title 2160p"),
            3 => doc(j, "Synthetic Quartz Lantern"),
            4 => doc(j, "Synthetic Quartz Collection"),
            _ => doc(j, "Unrelated Copper"),
        };
        d["entity_id"] = json!([0, 1, 2][(j % 3) as usize]);
        d["files"] = match j {
            10 => files(100, |i| format!("disc/{i}/midmark{}.mkv", i / 80)),
            16 => files(400, |i| format!("deepmark{}.lantern.mkv", i / 300)),
            22 => files(3000, |i| format!("part{i}.capmark{}.mkv", i / 1000)),
            _ => files(j % 4, |i| format!("copper sample {i}.mkv")),
        };
        docs.push(d);
    }
    (catalog, docs)
}

const MIXED_QUERIES: &[&str] = &[
    "lantern",
    "copper lantern",
    "lanterne cuivre",
    "synthetic quartz",
    "copper mkv",
    "midmark1",
    "deepmark1 lantern",
    "capmark0",
    "capmark2",
    "copper nowhere",
];

#[test]
fn resent_documents_keep_their_place_among_equal_scores() {
    let docs: Vec<Value> = (1..=600)
        .map(|j| {
            doc(
                j,
                if j <= 151 {
                    "Aster Hollow Falcon"
                } else {
                    "Synthetic Quartz"
                },
            )
        })
        .collect();
    let mut store = Store::build("resend", &[], &docs);
    let queries = ["Aster Hollow Falcon", "Falcon Quartz"];
    let built = store.rankings(&queries);
    let ranked = store.ranking(queries[0], "and", 500);
    assert_eq!(ranked.len(), 151);
    assert_eq!(ranked[0].0, hash(151));

    for j in [151usize, 1, 76] {
        store.upsert(&docs[j - 1..j]);
        assert_eq!(store.rankings(&queries), built, "after resending {j}");
    }
    store.upsert(&docs[150..151]);
    assert_eq!(store.rankings(&queries), built, "after a second resend");
    store.restart();
    assert_eq!(store.rankings(&queries), built, "after WAL replay");
}

#[test]
fn resent_catalogue_and_file_terms_match_the_built_index() {
    let (catalog, docs) = mixed_corpus();
    let mut store = Store::build("mixed", &catalog, &docs);
    let built = store.rankings(MIXED_QUERIES);
    assert_eq!(store.ranking("deepmark1", "and", 500).len(), 1);

    // Half live, half built, then everything live.
    let odd: Vec<Value> = docs.iter().step_by(2).cloned().collect();
    for batch in [&odd, &docs] {
        store.upsert(batch);
        assert_eq!(store.rankings(MIXED_QUERIES), built, "live");
        store.restart();
        assert_eq!(store.rankings(MIXED_QUERIES), built, "replayed");
    }

    // An update that leaves the files out still shows the built list, so it stays searchable.
    let partial: Vec<Value> = docs
        .iter()
        .cloned()
        .map(|mut d| {
            d.as_object_mut().unwrap().remove("files");
            d
        })
        .collect();
    store.upsert(&partial);
    assert_eq!(store.rankings(MIXED_QUERIES), built, "live without files");
    store.restart();
    assert_eq!(
        store.rankings(MIXED_QUERIES),
        built,
        "replayed without files"
    );
}

#[test]
fn all_live_documents_rank_like_a_generation_built_from_them() {
    let (catalog, docs) = mixed_corpus();
    let built = Store::build("full", &catalog, &docs).rankings(MIXED_QUERIES);
    let mut store = Store::build("live", &catalog, &[]);
    store.upsert(&docs);
    assert_eq!(store.rankings(MIXED_QUERIES), built, "live");
    store.restart();
    assert_eq!(store.rankings(MIXED_QUERIES), built, "replayed");
}

#[test]
fn new_and_changed_documents_compete_with_the_built_index() {
    let mut docs: Vec<Value> = (1..=50).map(|j| doc(j, "Aster Hollow Falcon")).collect();
    docs.push(doc(51, "Synthetic Quartz"));
    let mut store = Store::build("compete", &[], &docs);

    // 60 is newest, 0 is oldest, 51 now matches, and 50 only matches with a longer title.
    let changes = [
        doc(60, "Aster Hollow Falcon"),
        doc(0, "Aster Hollow Falcon"),
        doc(51, "Aster Hollow Falcon"),
        doc(50, "Aster Hollow Falcon and the Long Synthetic Subtitle"),
    ];
    store.upsert(&changes);
    let expected: Vec<String> = [60, 51]
        .into_iter()
        .chain((0..50).rev())
        .chain([50])
        .map(hash)
        .collect();
    for phase in ["live", "replayed"] {
        for mode in ["and", "or", "phrase"] {
            let got: Vec<String> = store
                .ranking("aster hollow falcon", mode, 500)
                .into_iter()
                .map(|(h, _)| h)
                .collect();
            assert_eq!(got, expected, "{phase} {mode}");
        }
        store.restart();
    }

    let mut current: Vec<Value> = docs[..49].to_vec();
    current.extend(changes);
    let rebuilt = Store::build("compete_rebuilt", &[], &current);
    let order = |s: &Store| -> Vec<String> {
        let ranked = s.ranking("aster hollow falcon", "and", 500);
        ranked.into_iter().map(|(h, _)| h).collect()
    };
    assert_eq!(order(&store), order(&rebuilt));
}

#[test]
fn catalogue_title_changes_reach_live_documents_before_a_restart() {
    let (catalog, docs) = mixed_corpus();
    let mut store = Store::build("retitle", &catalog, &docs);
    store.upsert(&docs);
    let queries = ["lantern", "copper lantern", "verdigris", "cuivre"];
    let before = store.rankings(&queries);
    assert!(store.ranking("verdigris", "and", 500).is_empty());

    store.rename_entity("11", "Verdigris Lamp");
    let live = store.rankings(&queries);
    assert_eq!(store.ranking("verdigris", "and", 500).len(), 20);
    store.restart();
    assert_eq!(store.rankings(&queries), live, "replayed");

    store.upsert(&docs);
    assert_eq!(store.rankings(&queries), live, "resent");
    assert_ne!(live, before);
}
