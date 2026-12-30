use crate::builder::{
    build_empty_generation, build_generation_from_ndjson, prune_old_generations_with_keep,
    BuildFileInput,
};
use arc_swap::ArcSwap;
use dh_tms_core::{CorePlane, DocExtrasPlane, DocExtrasRow};
use dh_tms_format::catalog::{ContentRecord, MmapContentCatalog};
use dh_tms_format::{read_current_manifest, FormatError};
use dh_tms_grammar::{
    parse_json_episodes, parse_release_name, resolve_episodes, title_hashes_from_str,
    tokenize_alnum, EpisodeSpec, ParsedRelease, CT_UNKNOWN, NUM_CONTENT_TYPES,
};
use dh_tms_hashdir::{encode_hex, parse_info_hash_hex, HashDir, InfoHash};
use dh_tms_policy::{PolicyError, PolicyOp, PolicyPlane, PolicyTier, RevokeReason};
use dh_tms_search::l0::{live_doc_terms, overflow_file_terms, L0Doc, MAX_L0_FILES};
use dh_tms_search::{
    CustomSearchPlane, FallbackEntitySpec, QueryMode, SearchError, MAX_VIDEO_CODEC,
    MAX_VIDEO_SOURCE,
};
use dh_tms_swarm::{SwarmError, SwarmPlane, SwarmUpdate};
use parking_lot::{Mutex, RwLock};
use serde::{Deserialize, Serialize};
use std::collections::{HashMap, HashSet};
use std::fs::{File, OpenOptions};
use std::io::{BufRead, BufReader, Write};
use std::path::{Path, PathBuf};
use std::sync::Arc;
use std::time::{SystemTime, UNIX_EPOCH};

#[derive(Debug)]
pub enum DaemonError {
    BadRequest(String),
    NotFound,
    TrigramsDisabled,
    TooManyCandidates,
    LeaseExpired {
        now_ms: u64,
        valid_until_ms: u64,
        pg_lsn: u64,
    },
    Internal(String),
}

impl From<FormatError> for DaemonError {
    fn from(e: FormatError) -> Self {
        Self::Internal(e.to_string())
    }
}

impl From<PolicyError> for DaemonError {
    fn from(e: PolicyError) -> Self {
        match e {
            PolicyError::LeaseExpired {
                now_ms,
                valid_until_ms,
                pg_lsn,
            } => Self::LeaseExpired {
                now_ms,
                valid_until_ms,
                pg_lsn,
            },
            PolicyError::WalRollback { .. } => Self::BadRequest(e.to_string()),
            other => Self::Internal(other.to_string()),
        }
    }
}

impl From<SearchError> for DaemonError {
    fn from(e: SearchError) -> Self {
        match e {
            SearchError::Policy(pe) => pe.into(),
            SearchError::TrigramsDisabled => Self::TrigramsDisabled,
            SearchError::TooManyCandidates => Self::TooManyCandidates,
            other => Self::Internal(other.to_string()),
        }
    }
}

impl From<SwarmError> for DaemonError {
    fn from(e: SwarmError) -> Self {
        match e {
            SwarmError::OutOfRange { doc_id, num_docs } => Self::BadRequest(format!(
                "doc_id {doc_id} out of range (num_docs={num_docs})"
            )),
            other => Self::Internal(other.to_string()),
        }
    }
}

pub fn now_epoch_ms() -> u64 {
    SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .map(|d| d.as_millis() as u64)
        .unwrap_or(0)
}

pub fn now_epoch_sec() -> u32 {
    (now_epoch_ms() / 1000) as u32
}

pub fn parse_tier(s: &str) -> Result<PolicyTier, DaemonError> {
    match s.to_ascii_lowercase().as_str() {
        "base" | "" => Ok(PolicyTier::Base),
        "pub" | "publication" => Ok(PolicyTier::Pub),
        "payload" => Ok(PolicyTier::Payload),
        other => Err(DaemonError::BadRequest(format!(
            "unknown policy tier: {other}"
        ))),
    }
}

pub fn parse_mode(s: &str) -> Result<QueryMode, DaemonError> {
    match s.to_ascii_lowercase().as_str() {
        "and" | "" => Ok(QueryMode::And),
        "or" => Ok(QueryMode::Or),
        "phrase" => Ok(QueryMode::Phrase),
        other => Err(DaemonError::BadRequest(format!(
            "unknown query mode: {other}"
        ))),
    }
}

pub fn parse_revoke_reason(s: &str) -> Result<RevokeReason, DaemonError> {
    match s.to_ascii_lowercase().as_str() {
        "quarantine" | "quarantined" => Ok(RevokeReason::Quarantine),
        "privacy" | "privacy_tainted" => Ok(RevokeReason::PrivacyTaint),
        "excluded" | "exclude" => Ok(RevokeReason::Excluded),
        "hold" | "held" => Ok(RevokeReason::Hold),
        "adult" => Ok(RevokeReason::Adult),
        "name_blocked" | "name" => Ok(RevokeReason::NameBlocked),
        "csam_delete" | "csam" | "delete" => Ok(RevokeReason::CsamOrDelete),
        other => Err(DaemonError::BadRequest(format!(
            "unknown revoke reason: {other}"
        ))),
    }
}

#[derive(Debug, Serialize)]
pub struct HealthResponse {
    pub status: String,
    pub engine: String,
    pub generation_id: u64,
    pub num_docs: usize,
    pub pg_lsn: u64,
    pub policy_wal_lsn: u64,
    pub lease_active: bool,
    pub lease_remaining_ms: u64,
    pub l0_count: usize,
    pub l0_wal_bytes: u64,
    pub base_eligible: u64,
    pub pub_eligible: u64,
    pub payload_eligible: u64,
}

#[derive(Debug, Serialize)]
pub struct FileEntryResp {
    pub path: String,
    pub size: u64,
    pub extension: String,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct CatalogAltIdentifier {
    pub source: String,
    pub id: String,
}

#[derive(Default)]
struct HydratedCatalogFields {
    content_source: Option<String>,
    content_id: Option<String>,
    content_title: Option<String>,
    alt_identifiers: Vec<CatalogAltIdentifier>,
    year: u16,
}

#[derive(Debug, Deserialize)]
pub struct CatalogUpsertRequest {
    #[serde(default)]
    pub content_type: u8,
    pub source: String,
    pub id: String,
    pub title: String,
    #[serde(default)]
    pub original_title: String,
    #[serde(default, alias = "year")]
    pub release_year: u16,
    #[serde(default)]
    pub adult: bool,
    #[serde(default)]
    pub alt_identifiers: Vec<CatalogAltIdentifier>,
}

#[derive(Debug, Serialize)]
pub struct CatalogUpsertResponse {
    pub ok: bool,
    pub entity_id: u32,
}

#[derive(Debug, Serialize)]
pub struct DocHit {
    pub doc_id: u32,
    pub score: f32,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub info_hash_v1: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub info_hash_v2: Option<String>,
    pub magnet_xt: String,
    pub name: String,
    pub size_bytes: u64,
    pub content_type: u8,
    pub resolution: u8,
    pub is_anime: bool,
    pub video_3d: u8,
    pub video_source: u8,
    pub video_codec: u8,
    pub entity_id: u32,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub content_source: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub content_id: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub content_title: Option<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub alt_identifiers: Vec<CatalogAltIdentifier>,
    pub year: u16,
    pub published_epoch: u32,
    pub created_epoch: u32,
    pub files_count: u32,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub episodes_json: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub release_group: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub seeders: Option<u32>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub leechers: Option<u32>,
    pub seeders_authoritative: bool,
    pub tracker_checked_at: u32,
    pub peak_seeders: u16,
    pub checked_epoch_min: u32,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub files: Option<Vec<FileEntryResp>>,
}

pub use dh_tms_search::SearchFilterClause as FilterClause;

#[derive(Debug, Deserialize)]
pub struct SearchRequest {
    pub query: String,
    #[serde(default)]
    pub mode: String,
    #[serde(default)]
    pub tier: String,
    #[serde(default = "default_limit")]
    pub limit: usize,
    #[serde(default)]
    pub tv_season: Option<u16>,
    #[serde(default)]
    pub tv_episode: Option<u16>,
    #[serde(default)]
    pub include_facets: bool,
    #[serde(default)]
    pub include_files: bool,
    #[serde(default)]
    pub any_clauses: Vec<FilterClause>,
    #[serde(default)]
    pub min_seeders: Option<u32>,
    #[serde(default)]
    pub require_v1: bool,
    #[serde(default)]
    pub now_epoch: Option<u32>,
}

fn default_limit() -> usize {
    100
}

#[derive(Debug, Serialize)]
pub struct SearchResponse {
    pub docs: Vec<DocHit>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub total_facets: Option<u64>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub ct_facets: Option<[u64; NUM_CONTENT_TYPES]>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub res_facets: Option<[u64; 10]>,
}

#[derive(Debug, Deserialize)]
pub struct LookupRequest {
    /// Exact catalog links only. Skip all title fallback, even for a sparse page.
    #[serde(default)]
    pub linked_only: bool,
    #[serde(default)]
    pub entity_id: u32,
    #[serde(default)]
    pub content_type: u8,
    #[serde(default)]
    pub content_source: String,
    #[serde(default)]
    pub content_id: String,
    #[serde(default)]
    pub titles: Vec<String>,
    #[serde(default)]
    pub year: u16,
    #[serde(default)]
    pub season: Option<u16>,
    #[serde(default)]
    pub episode: Option<u16>,
    #[serde(default)]
    pub tier: String,
    #[serde(default = "default_limit")]
    pub limit: usize,
    #[serde(default)]
    pub include_files: bool,
    #[serde(default)]
    pub require_v1: bool,
    #[serde(default)]
    pub now_epoch: Option<u32>,
}

#[derive(Debug, Serialize)]
pub struct LookupResponse {
    pub linked: Vec<DocHit>,
    pub unlinked: Vec<DocHit>,
    pub entity_found: bool,
}

#[derive(Debug, Deserialize)]
pub struct RssRequest {
    #[serde(default)]
    pub content_type: Option<u8>,
    #[serde(default)]
    pub tier: String,
    #[serde(default = "default_limit")]
    pub limit: usize,
    #[serde(default)]
    pub offset: usize,
    #[serde(default)]
    pub include_files: bool,
    #[serde(default)]
    pub include_total: bool,
    #[serde(default)]
    pub any_clauses: Vec<FilterClause>,
    #[serde(default)]
    pub min_seeders: Option<u32>,
    #[serde(default)]
    pub require_v1: bool,
    #[serde(default)]
    pub now_epoch: Option<u32>,
}

#[derive(Debug, Serialize)]
pub struct RssResponse {
    pub docs: Vec<DocHit>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub total_count: Option<u64>,
}

#[derive(Debug, Deserialize)]
pub struct DashstatsRequest {
    #[serde(default)]
    pub tier: String,
    #[serde(default)]
    pub now_epoch: Option<u32>,
}

#[derive(Debug, Serialize)]
pub struct DashstatsResponse {
    pub movies_30d: u64,
    pub movies_linked_30d: u64,
    pub tv_30d: u64,
    pub tv_linked_30d: u64,
}

#[derive(Debug, Deserialize)]
pub struct SubstringRequest {
    pub substring: String,
    #[serde(default)]
    pub tier: String,
    #[serde(default = "default_limit")]
    pub limit: usize,
    #[serde(default)]
    pub include_files: bool,
    #[serde(default)]
    pub hash_order: bool,
    #[serde(default)]
    pub after_info_hash: Option<String>,
    #[serde(default)]
    pub now_epoch: Option<u32>,
}

#[derive(Debug, Deserialize)]
pub struct SyncResolveRequest {
    pub info_hashes: Vec<String>,
}

#[derive(Debug, Serialize)]
pub struct SyncResolveResponse {
    pub docs: HashMap<String, Option<u32>>,
}

#[derive(Debug, Deserialize)]
pub struct HydrateRequest {
    #[serde(default)]
    pub doc_ids: Vec<u32>,
    #[serde(default)]
    pub info_hashes: Vec<String>,
    #[serde(default)]
    pub tier: String,
    #[serde(default)]
    pub now_epoch: Option<u32>,
}

#[derive(Debug, Deserialize)]
pub struct HashLookupRequest {
    pub info_hash: String,
    #[serde(default)]
    pub tier: String,
    #[serde(default)]
    pub now_epoch: Option<u32>,
}

#[derive(Debug, Serialize)]
pub struct HashLookupResponse {
    pub found: bool,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub doc_id: Option<u32>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub info_hash_v1: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub info_hash_v2: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub magnet_xt: Option<String>,
    pub eligible: bool,
}

#[derive(Debug, Deserialize)]
pub struct PolicyRevokeRequest {
    #[serde(default)]
    pub doc_id: Option<u32>,
    #[serde(default)]
    pub info_hash: Option<String>,
    pub reason: String,
    pub pg_lsn: u64,
    #[serde(default = "default_true")]
    pub sync: bool,
}

fn default_true() -> bool {
    true
}

#[derive(Debug, Serialize)]
pub struct PolicyRevokeResponse {
    pub ok: bool,
    pub doc_id: u32,
    pub pg_lsn: u64,
}

#[derive(Debug, Deserialize)]
pub struct PolicyLeaseRequest {
    pub pg_lsn: u64,
    pub ttl_ms: u64,
    #[serde(default)]
    pub expected_generation_id: Option<u64>,
    #[serde(default)]
    pub expected_min_wal_lsn: Option<u64>,
}

#[derive(Debug, Serialize)]
pub struct PolicyLeaseResponse {
    pub ok: bool,
    pub pg_lsn: u64,
    pub lease_until_ms: u64,
}

#[derive(Debug, Deserialize)]
pub struct SwarmUpdateItem {
    #[serde(default)]
    pub doc_id: Option<u32>,
    #[serde(default)]
    pub info_hash: Option<String>,
    #[serde(default)]
    pub seeders: Option<u32>,
    #[serde(default)]
    pub leechers: Option<u32>,
    pub checked_epoch_min: u32,
    #[serde(default)]
    pub tracker_id: u8,
    #[serde(default)]
    pub seeders_authoritative: Option<bool>,
    #[serde(default)]
    pub tracker_checked_at: Option<u32>,
}

#[derive(Debug, Deserialize)]
pub struct SwarmUpdateRequest {
    pub updates: Vec<SwarmUpdateItem>,
    #[serde(default = "default_true")]
    pub sync: bool,
}

#[derive(Debug, Serialize)]
pub struct SwarmUpdateResponse {
    pub ok: bool,
    pub seq: u64,
    pub applied: usize,
}

#[derive(Debug, Deserialize)]
pub struct SwarmSelectStaleRequest {
    #[serde(default = "default_limit")]
    pub limit: usize,
    #[serde(default)]
    pub now_epoch_min: Option<u32>,
    #[serde(default = "default_min_age")]
    pub min_age_min: u32,
}

fn default_min_age() -> u32 {
    360
}

#[derive(Debug, Serialize)]
pub struct StaleSwarmItem {
    pub doc_id: u32,
    pub info_hash_v1: String,
    pub checked_epoch_min: u32,
}

#[derive(Debug, Serialize)]
pub struct SwarmSelectStaleResponse {
    pub items: Vec<StaleSwarmItem>,
}

#[derive(Debug, Deserialize)]
pub struct L0UpsertItem {
    #[serde(default)]
    pub doc_id: Option<u32>,
    #[serde(default)]
    pub info_hash_v1: Option<String>,
    #[serde(default)]
    pub info_hash_v2: Option<String>,
    pub name: String,
    #[serde(default)]
    pub size_bytes: u64,
    pub content_type: u8,
    #[serde(default)]
    pub resolution: u8,
    #[serde(default)]
    pub is_anime: bool,
    #[serde(default)]
    pub is_3d: bool,
    #[serde(default)]
    pub video_3d: u8,
    #[serde(default)]
    pub video_source: u8,
    #[serde(default)]
    pub video_codec: u8,
    #[serde(default)]
    pub entity_id: u32,
    #[serde(default)]
    pub year: u16,
    pub published_epoch: u32,
    pub created_epoch: u32,
    #[serde(default)]
    pub files_count: u32,
    #[serde(default)]
    pub file_paths: Vec<String>,
    #[serde(default)]
    pub files: Vec<BuildFileInput>,
    #[serde(default)]
    pub episodes_json: Option<String>,
    #[serde(default)]
    pub release_group: Option<String>,
    #[serde(default)]
    pub seeders_authoritative: bool,
    #[serde(default)]
    pub tracker_checked_at: u32,
}

#[derive(Debug, Deserialize)]
pub struct L0UpsertRequest {
    pub docs: Vec<L0UpsertItem>,
    #[serde(default = "default_true")]
    pub sync: bool,
}

#[derive(Debug, Serialize)]
pub struct L0UpsertResponse {
    pub ok: bool,
    pub upserted: usize,
    pub l0_count: usize,
    pub l0_wal_bytes: u64,
    pub doc_ids: Vec<u32>,
}

#[derive(Debug, Serialize, Deserialize)]
struct CatalogOverlayWalEntry {
    entity_id: u32,
    content_type: u8,
    source: String,
    id: String,
    title: String,
    original_title: String,
    year: u16,
    adult: bool,
    alt_identifiers: Vec<(String, String)>,
}

/// In-memory L0 catalog overlay layered over an immutable `MmapContentCatalog`,
/// assigning monotonic `entity_id`s above `mmap_catalog.len()` and persisting
/// live upserts to a compact generation-scoped JSONL WAL.
pub struct L0CatalogOverlay {
    next_entity_id: u32,
    by_id: HashMap<u32, ContentRecord>,
    by_canonical: HashMap<(u8, String, String), u32>,
    by_alt: HashMap<(u8, String, String), Vec<u32>>,
    wal_path: PathBuf,
}

impl L0CatalogOverlay {
    pub fn open(wal_path: PathBuf, min_next_entity_id: u32) -> Result<Self, DaemonError> {
        let mut ov = Self {
            next_entity_id: min_next_entity_id.max(1),
            by_id: HashMap::new(),
            by_canonical: HashMap::new(),
            by_alt: HashMap::new(),
            wal_path,
        };
        if ov.wal_path.exists() {
            let f = File::open(&ov.wal_path)
                .map_err(|e| DaemonError::Internal(format!("open catalog l0 wal: {e}")))?;
            let file_len = f
                .metadata()
                .map_err(|e| DaemonError::Internal(format!("stat catalog l0 wal: {e}")))?
                .len();
            let mut rdr = BufReader::new(f);
            let mut valid_offset: u64 = 0;
            let mut line = String::new();
            loop {
                line.clear();
                let n = match rdr.read_line(&mut line) {
                    Ok(0) => break,
                    Ok(n) => n,
                    Err(_) => break,
                };
                if !line.ends_with('\n') {
                    // Partial trailing crash line without newline terminator.
                    break;
                }
                let trimmed = line.trim();
                if trimmed.is_empty() {
                    valid_offset = valid_offset.saturating_add(n as u64);
                    continue;
                }
                let Ok(ent) = serde_json::from_str::<CatalogOverlayWalEntry>(trimmed) else {
                    break; // ignore truncated/corrupt trailing crash line
                };
                let rec = ContentRecord {
                    entity_id: ent.entity_id,
                    content_type: ent.content_type,
                    year: ent.year,
                    adult: ent.adult,
                    source: ent.source,
                    id: ent.id,
                    title: ent.title,
                    original_title: ent.original_title,
                    strict_title_hashes: Vec::new(),
                    family_hashes: Vec::new(),
                    alt_identifiers: ent.alt_identifiers,
                };
                ov.apply_mem(rec);
                valid_offset = valid_offset.saturating_add(n as u64);
            }
            drop(rdr);
            if valid_offset < file_len {
                let trunc_f = OpenOptions::new()
                    .write(true)
                    .open(&ov.wal_path)
                    .map_err(|e| DaemonError::Internal(format!("truncate catalog l0 wal: {e}")))?;
                trunc_f
                    .set_len(valid_offset)
                    .map_err(|e| DaemonError::Internal(format!("set_len catalog l0 wal: {e}")))?;
                trunc_f
                    .sync_data()
                    .map_err(|e| DaemonError::Internal(format!("sync catalog l0 wal: {e}")))?;
            }
        }
        Ok(ov)
    }

    fn apply_mem(&mut self, rec: ContentRecord) {
        let eid = rec.entity_id;
        if eid >= self.next_entity_id {
            self.next_entity_id = eid.saturating_add(1);
        }
        if let Some(old) = self.by_id.remove(&eid) {
            self.by_canonical
                .remove(&(old.content_type, old.source, old.id));
            for (asrc, aval) in old.alt_identifiers {
                if let Some(list) = self.by_alt.get_mut(&(old.content_type, asrc, aval)) {
                    list.retain(|&id| id != eid);
                }
            }
        }
        self.by_canonical
            .insert((rec.content_type, rec.source.clone(), rec.id.clone()), eid);
        for (asrc, aval) in &rec.alt_identifiers {
            let list = self
                .by_alt
                .entry((rec.content_type, asrc.clone(), aval.clone()))
                .or_default();
            if !list.contains(&eid) {
                list.push(eid);
            }
        }
        self.by_id.insert(eid, rec);
    }

    pub fn get_by_entity_id(&self, entity_id: u32) -> Option<ContentRecord> {
        self.by_id.get(&entity_id).cloned()
    }

    pub fn contains_entity_id(&self, entity_id: u32) -> bool {
        self.by_id.contains_key(&entity_id)
    }

    pub fn find_by_canonical(&self, ct: u8, source: &str, id: &str) -> Option<ContentRecord> {
        if let Some(&eid) = self
            .by_canonical
            .get(&(ct, source.to_string(), id.to_string()))
        {
            return self.by_id.get(&eid).cloned();
        }
        if ct != 0 {
            if let Some(&eid) = self
                .by_canonical
                .get(&(0, source.to_string(), id.to_string()))
            {
                return self.by_id.get(&eid).cloned();
            }
        } else {
            for probe_ct in [1u8, 2u8] {
                if let Some(&eid) =
                    self.by_canonical
                        .get(&(probe_ct, source.to_string(), id.to_string()))
                {
                    return self.by_id.get(&eid).cloned();
                }
            }
            for rec in self.by_id.values() {
                if rec.source == source && rec.id == id {
                    return Some(rec.clone());
                }
            }
        }
        None
    }

    pub fn find_by_alt_id(&self, ct: u8, attr_source: &str, attr_val: &str) -> Vec<ContentRecord> {
        let mut out = Vec::new();
        let mut seen = HashSet::new();
        let mut push_key = |probe_ct: u8| {
            if let Some(ids) =
                self.by_alt
                    .get(&(probe_ct, attr_source.to_string(), attr_val.to_string()))
            {
                for &eid in ids {
                    if seen.insert(eid) {
                        if let Some(rec) = self.by_id.get(&eid) {
                            out.push(rec.clone());
                        }
                    }
                }
            }
        };
        push_key(ct);
        if ct != 0 {
            push_key(0);
        } else {
            for probe_ct in [1u8, 2u8] {
                push_key(probe_ct);
            }
            for ((_, s, v), ids) in &self.by_alt {
                if s == attr_source && v == attr_val {
                    for &eid in ids {
                        if seen.insert(eid) {
                            if let Some(rec) = self.by_id.get(&eid) {
                                out.push(rec.clone());
                            }
                        }
                    }
                }
            }
        }
        out
    }

    pub fn upsert(&mut self, mut rec: ContentRecord) -> Result<u32, DaemonError> {
        if rec.entity_id == 0 {
            if let Some(&existing) =
                self.by_canonical
                    .get(&(rec.content_type, rec.source.clone(), rec.id.clone()))
            {
                rec.entity_id = existing;
            } else {
                let eid = self.next_entity_id.max(1);
                self.next_entity_id = eid.saturating_add(1);
                rec.entity_id = eid;
            }
        }
        // The PostgreSQL delta query intentionally overlaps its previous window.
        // Replayed identical rows already have a durable WAL record.
        rec.alt_identifiers.sort_unstable();
        rec.alt_identifiers.dedup();
        if self.by_id.get(&rec.entity_id) == Some(&rec) {
            return Ok(rec.entity_id);
        }
        let ent = CatalogOverlayWalEntry {
            entity_id: rec.entity_id,
            content_type: rec.content_type,
            source: rec.source.clone(),
            id: rec.id.clone(),
            title: rec.title.clone(),
            original_title: rec.original_title.clone(),
            year: rec.year,
            adult: rec.adult,
            alt_identifiers: rec.alt_identifiers.clone(),
        };
        let mut line =
            serde_json::to_vec(&ent).map_err(|e| DaemonError::Internal(e.to_string()))?;
        line.push(b'\n');
        let mut f = OpenOptions::new()
            .create(true)
            .append(true)
            .open(&self.wal_path)
            .map_err(|e| DaemonError::Internal(format!("open catalog l0 wal: {e}")))?;
        f.write_all(&line)
            .map_err(|e| DaemonError::Internal(format!("write catalog l0 wal: {e}")))?;
        f.flush()
            .map_err(|e| DaemonError::Internal(format!("flush catalog l0 wal: {e}")))?;
        f.sync_data()
            .map_err(|e| DaemonError::Internal(format!("sync catalog l0 wal: {e}")))?;
        let eid = rec.entity_id;
        self.apply_mem(rec);
        Ok(eid)
    }
}

#[derive(Debug, Serialize, Deserialize)]
struct SwarmAuthWalEntry {
    doc_id: u32,
    #[serde(default)]
    clear: bool,
    #[serde(default)]
    seeders_authoritative: bool,
    #[serde(default)]
    tracker_checked_at: u32,
}

/// Durable generation-scoped JSONL WAL persisting live `(seeders_authoritative, tracker_checked_at)`
/// overrides alongside `swarm.wal` so tracker authority survives daemon restarts.
struct SwarmAuthOverlay {
    entries: HashMap<u32, (bool, u32)>,
    wal_path: PathBuf,
}

impl SwarmAuthOverlay {
    fn open(wal_path: PathBuf) -> Result<Self, DaemonError> {
        let mut ov = Self {
            entries: HashMap::new(),
            wal_path,
        };
        if ov.wal_path.exists() {
            let f = File::open(&ov.wal_path)
                .map_err(|e| DaemonError::Internal(format!("open swarm auth wal: {e}")))?;
            let file_len = f
                .metadata()
                .map_err(|e| DaemonError::Internal(format!("stat swarm auth wal: {e}")))?
                .len();
            let mut rdr = BufReader::new(f);
            let mut valid_offset: u64 = 0;
            let mut line = String::new();
            loop {
                line.clear();
                let n = match rdr.read_line(&mut line) {
                    Ok(0) => break,
                    Ok(n) => n,
                    Err(_) => break,
                };
                if !line.ends_with('\n') {
                    break;
                }
                let trimmed = line.trim();
                if trimmed.is_empty() {
                    valid_offset = valid_offset.saturating_add(n as u64);
                    continue;
                }
                let Ok(ent) = serde_json::from_str::<SwarmAuthWalEntry>(trimmed) else {
                    break;
                };
                if ent.clear {
                    ov.entries.remove(&ent.doc_id);
                } else {
                    ov.entries.insert(
                        ent.doc_id,
                        (ent.seeders_authoritative, ent.tracker_checked_at),
                    );
                }
                valid_offset = valid_offset.saturating_add(n as u64);
            }
            drop(rdr);
            if valid_offset < file_len {
                let trunc_f = OpenOptions::new()
                    .write(true)
                    .open(&ov.wal_path)
                    .map_err(|e| DaemonError::Internal(format!("truncate swarm auth wal: {e}")))?;
                trunc_f
                    .set_len(valid_offset)
                    .map_err(|e| DaemonError::Internal(format!("set_len swarm auth wal: {e}")))?;
                trunc_f
                    .sync_data()
                    .map_err(|e| DaemonError::Internal(format!("sync swarm auth wal: {e}")))?;
            }
        }
        Ok(ov)
    }

    fn get(&self, doc_id: u32) -> Option<(bool, u32)> {
        self.entries.get(&doc_id).copied()
    }

    fn append_entries(&self, records: &[SwarmAuthWalEntry]) -> Result<(), DaemonError> {
        if records.is_empty() {
            return Ok(());
        }
        let mut buf = Vec::with_capacity(records.len() * 64);
        for rec in records {
            let line = serde_json::to_vec(rec)
                .map_err(|e| DaemonError::Internal(format!("encode swarm auth wal: {e}")))?;
            buf.extend_from_slice(&line);
            buf.push(b'\n');
        }
        let mut f = OpenOptions::new()
            .create(true)
            .append(true)
            .open(&self.wal_path)
            .map_err(|e| DaemonError::Internal(format!("open swarm auth wal: {e}")))?;
        f.write_all(&buf)
            .map_err(|e| DaemonError::Internal(format!("write swarm auth wal: {e}")))?;
        f.flush()
            .map_err(|e| DaemonError::Internal(format!("flush swarm auth wal: {e}")))?;
        f.sync_data()
            .map_err(|e| DaemonError::Internal(format!("sync swarm auth wal: {e}")))?;
        Ok(())
    }

    fn set_batch(&mut self, updates: &[(u32, bool, u32)]) -> Result<(), DaemonError> {
        if updates.is_empty() {
            return Ok(());
        }
        let records: Vec<SwarmAuthWalEntry> = updates
            .iter()
            .map(|&(doc_id, auth, checked_at)| SwarmAuthWalEntry {
                doc_id,
                clear: false,
                seeders_authoritative: auth,
                tracker_checked_at: checked_at,
            })
            .collect();
        self.append_entries(&records)?;
        for &(doc_id, auth, checked_at) in updates {
            self.entries.insert(doc_id, (auth, checked_at));
        }
        Ok(())
    }

    fn clear_present(&mut self, doc_ids: &[u32]) -> Result<(), DaemonError> {
        let mut records = Vec::new();
        for &doc_id in doc_ids {
            if self.entries.contains_key(&doc_id) {
                records.push(SwarmAuthWalEntry {
                    doc_id,
                    clear: true,
                    seeders_authoritative: false,
                    tracker_checked_at: 0,
                });
            }
        }
        if records.is_empty() {
            return Ok(());
        }
        self.append_entries(&records)?;
        for rec in &records {
            self.entries.remove(&rec.doc_id);
        }
        Ok(())
    }

    fn compact(&mut self) -> Result<(), DaemonError> {
        if !self.wal_path.exists() && self.entries.is_empty() {
            return Ok(());
        }
        let tmp_path = self.wal_path.with_extension("wal.tmp");
        let mut buf = Vec::with_capacity(self.entries.len() * 64);
        for (&doc_id, &(auth, checked_at)) in &self.entries {
            let rec = SwarmAuthWalEntry {
                doc_id,
                clear: false,
                seeders_authoritative: auth,
                tracker_checked_at: checked_at,
            };
            let line = serde_json::to_vec(&rec)
                .map_err(|e| DaemonError::Internal(format!("encode swarm auth wal: {e}")))?;
            buf.extend_from_slice(&line);
            buf.push(b'\n');
        }
        let mut f = OpenOptions::new()
            .create(true)
            .write(true)
            .truncate(true)
            .open(&tmp_path)
            .map_err(|e| DaemonError::Internal(format!("open swarm auth tmp wal: {e}")))?;
        f.write_all(&buf)
            .map_err(|e| DaemonError::Internal(format!("write swarm auth tmp wal: {e}")))?;
        f.flush()
            .map_err(|e| DaemonError::Internal(format!("flush swarm auth tmp wal: {e}")))?;
        f.sync_data()
            .map_err(|e| DaemonError::Internal(format!("sync swarm auth tmp wal: {e}")))?;
        drop(f);
        std::fs::rename(&tmp_path, &self.wal_path)
            .map_err(|e| DaemonError::Internal(format!("rename swarm auth wal: {e}")))?;
        Ok(())
    }
}

pub struct DaemonEngine {
    pub generation_id: u64,
    pub core: CorePlane,
    pub extras: Option<DocExtrasPlane>,
    pub hash_dir: HashDir,
    pub policy: PolicyPlane,
    pub swarm: SwarmPlane,
    pub catalog: MmapContentCatalog,
    pub l0_catalog: RwLock<L0CatalogOverlay>,
    pub search: CustomSearchPlane,
    swarm_writer: Mutex<()>,
    /// Keeps the terms of live documents in step with the catalogue titles they include.
    l0_writer: Mutex<()>,
    swarm_auth_overrides: RwLock<SwarmAuthOverlay>,
    pub allow_clock_override: bool,
}

struct ReadFilters<'a> {
    engine: &'a DaemonEngine,
    clauses: &'a [FilterClause],
    tv: Option<(u16, Option<u16>)>,
    mask: Option<roaring::RoaringBitmap>,
    require_v1: bool,
    min_seeders: Option<u32>,
}

impl ReadFilters<'_> {
    fn matches_l0(&self, doc: &L0Doc) -> bool {
        self.tv.is_none_or(|(s, e)| doc.matches_tv(s, e))
            && (self.clauses.is_empty() || self.clauses.iter().any(|c| c.matches_l0(doc)))
    }

    fn matches_doc(&self, id: u32) -> bool {
        (!self.require_v1 || self.engine.has_v1_hash(id))
            && self.min_seeders.is_none_or(|min| {
                self.engine
                    .swarm
                    .read(id)
                    .ok()
                    .and_then(|sw| sw.seeders)
                    .is_some_and(|n| n >= min)
            })
    }
}

fn parse_pg_lsn_text(raw: &str) -> u64 {
    let Some((hi_s, lo_s)) = raw.trim().split_once('/') else {
        return 0;
    };
    let Ok(hi) = u64::from_str_radix(hi_s.trim(), 16) else {
        return 0;
    };
    let Ok(lo) = u64::from_str_radix(lo_s.trim(), 16) else {
        return 0;
    };
    (hi << 32) | (lo & 0xFFFF_FFFF)
}

impl DaemonEngine {
    pub fn open(
        db_root: &Path,
        wal_dir: &Path,
        initial_pg_lsn: u64,
        initial_lease_ttl_ms: u64,
    ) -> Result<Self, DaemonError> {
        let (manifest, gen_dir) = read_current_manifest(db_root)?;
        let gid = manifest.generation_id;
        let manifest_lsn = parse_pg_lsn_text(&manifest.pg_lsn);
        let effective_initial_lsn = if initial_pg_lsn <= 1 {
            initial_pg_lsn.max(manifest_lsn)
        } else {
            initial_pg_lsn
        };
        let gen_wal_dir = wal_dir.join(format!("gen-{gid:016x}"));
        std::fs::create_dir_all(&gen_wal_dir).map_err(|e| DaemonError::Internal(e.to_string()))?;
        let now_s = now_epoch_sec();
        let now_m = now_epoch_ms();
        let lease_until = now_m.saturating_add(initial_lease_ttl_ms);

        // Seed writable swarm.chk into generation-scoped wal_dir so immutable generations and
        // concurrent readers across hot-swaps never collide on a live mmap.
        let wal_swarm_chk = gen_wal_dir.join("swarm.chk");
        if !wal_swarm_chk.exists() {
            std::fs::copy(gen_dir.join("swarm.chk"), &wal_swarm_chk)
                .map_err(|e| DaemonError::Internal(format!("seed swarm.chk: {e}")))?;
        }

        let core = CorePlane::open(&gen_dir, Some(gid))?;
        let extras = DocExtrasPlane::open_optional(&gen_dir, Some(gid), core.num_docs)?;
        let hash_dir = HashDir::open(&gen_dir, Some(gid))?;
        let policy = PolicyPlane::open_with_base_lsn(
            &gen_dir,
            &gen_wal_dir.join("policy.wal"),
            Some(gid),
            now_s,
            manifest_lsn,
            effective_initial_lsn,
            lease_until,
        )?;
        let swarm = SwarmPlane::open(&gen_wal_dir, &gen_wal_dir.join("swarm.wal"), Some(gid))?;
        let catalog = MmapContentCatalog::open(&gen_dir.join("catalog.bin"), Some(gid))?;
        let l0_catalog =
            L0CatalogOverlay::open(gen_wal_dir.join("catalog_l0.wal"), catalog.len() as u32)?;
        let search = CustomSearchPlane::open(&gen_dir, &gen_wal_dir.join("l0.wal"), Some(gid))?;
        let swarm_auth_overrides = SwarmAuthOverlay::open(gen_wal_dir.join("swarm_auth.wal"))?;

        let eng = Self {
            generation_id: gid,
            core,
            extras,
            hash_dir,
            policy,
            swarm,
            catalog,
            l0_catalog: RwLock::new(l0_catalog),
            search,
            swarm_writer: Mutex::new(()),
            l0_writer: Mutex::new(()),
            swarm_auth_overrides: RwLock::new(swarm_auth_overrides),
            allow_clock_override: false,
        };

        // The L0 WAL holds neither catalogue titles nor file lists left out of a partial update.
        // Add their terms so that a restart ranks live documents as before.
        eng.search.l0.rebuild_terms(|doc| {
            let partial = doc.files.is_empty() && (doc.doc_id as usize) < eng.core.num_docs;
            if doc.entity_id == 0 && !partial {
                return Ok(None);
            }
            eng.live_terms(doc, &parse_release_name(&doc.name))
                .map(Some)
        })?;

        Ok(eng)
    }

    /// Search terms of a live document, as a rebuild would index it: with its catalogue
    /// titles, and with the base file list if the update left the files out.
    fn live_terms(
        &self,
        doc: &L0Doc,
        parsed: &ParsedRelease,
    ) -> Result<Vec<(u64, u16)>, DaemonError> {
        let mut entity_tokens = Vec::new();
        if let Some(rec) = self.get_by_entity_id(doc.entity_id)? {
            entity_tokens = tokenize_alnum(&rec.title);
            entity_tokens.extend(tokenize_alnum(&rec.original_title));
        }
        let base_files = if doc.files.is_empty() && (doc.doc_id as usize) < self.core.num_docs {
            self.core.hydrate_full(doc.doc_id)?.files
        } else {
            Vec::new()
        };
        let paths = doc
            .files
            .iter()
            .map(|(path, _, _)| path.as_str())
            .chain(base_files.iter().map(|f| f.path.as_str()));
        Ok(live_doc_terms(
            self.search.term_seed,
            parsed,
            &entity_tokens,
            paths,
            &doc.overflow_file_terms,
        ))
    }

    pub fn health(&self) -> HealthResponse {
        let now_m = now_epoch_ms();
        let until = self.policy.lease().valid_until_ms();
        let active = now_m <= until;
        let rem = until.saturating_sub(now_m);
        let snap = self.policy.snapshot();
        HealthResponse {
            status: if active {
                "ok".into()
            } else {
                "lease_expired".into()
            },
            engine: "dh-tms-custom-v0.3".into(),
            generation_id: self.generation_id,
            num_docs: self.core.num_docs,
            pg_lsn: self.policy.lease().applied_lsn(),
            policy_wal_lsn: self.policy.durable_wal_lsn(),
            lease_active: active,
            lease_remaining_ms: rem,
            l0_count: self.search.l0.len(),
            l0_wal_bytes: self.search.l0.wal_bytes(),
            base_eligible: snap.base_eligible.len(),
            pub_eligible: snap.pub_eligible.len(),
            payload_eligible: snap.payload_eligible.len(),
        }
    }

    #[inline]
    fn effective_now_sec(&self, req_now: Option<u32>) -> u32 {
        let real = now_epoch_sec();
        if self.allow_clock_override {
            req_now.unwrap_or(real)
        } else {
            // Production default: never allow caller-supplied timestamps to wind the clock back
            // and bypass PayloadProof v2 expiry.
            real
        }
    }

    #[inline]
    fn fresh_now(&self, req_now: Option<u32>) -> (u32, u64) {
        let now_m = now_epoch_ms();
        let real_s = (now_m / 1000) as u32;
        let now_s = if self.allow_clock_override {
            req_now.unwrap_or(real_s)
        } else {
            real_s
        };
        (now_s, now_m)
    }

    #[inline]
    fn has_v1_hash(&self, doc_id: u32) -> bool {
        if (doc_id as usize) < self.core.num_docs {
            self.hash_dir.get_v1_for_doc(doc_id).is_some()
        } else {
            self.search.l0.has_v1_hash(doc_id)
        }
    }

    fn primary_hash_bytes(&self, doc_id: u32) -> Option<Vec<u8>> {
        let (v1, v2) = self.doc_hashes_any(doc_id);
        if let Some(h1) = v1 {
            Some(h1.to_vec())
        } else {
            v2.map(|h2| h2.to_vec())
        }
    }

    fn lookup_hash_any(&self, ih: &InfoHash) -> Option<u32> {
        if let Some(d) = self.hash_dir.get(ih) {
            return Some(d);
        }
        match ih {
            InfoHash::V1(h) => self.search.l0.lookup_hash_v1(h),
            InfoHash::V2(h) => self.search.l0.lookup_hash_v2(h),
        }
    }

    fn doc_hashes_any(&self, doc_id: u32) -> (Option<[u8; 20]>, Option<[u8; 32]>) {
        if (doc_id as usize) < self.core.num_docs {
            return self.hash_dir.get_hashes_for_doc(doc_id);
        }
        if let Some(ov) = self.search.l0.shared_doc(doc_id) {
            return (ov.info_hash_v1, ov.info_hash_v2);
        }
        (None, None)
    }

    fn resolve_doc_id(
        &self,
        doc_id: Option<u32>,
        info_hash: Option<&str>,
    ) -> Result<u32, DaemonError> {
        if let Some(d) = doc_id {
            if (d as usize) >= self.core.num_docs
                && ((d as usize) >= self.policy.max_docs || self.search.l0.shared_doc(d).is_none())
            {
                return Err(DaemonError::BadRequest(format!("doc_id {d} out of range")));
            }
            return Ok(d);
        }
        let raw = info_hash
            .ok_or_else(|| DaemonError::BadRequest("doc_id or info_hash required".into()))?;
        let ih = parse_info_hash_hex(raw).ok_or_else(|| {
            DaemonError::BadRequest("invalid info_hash hex (expected 40 or 64 hex chars)".into())
        })?;
        self.lookup_hash_any(&ih)
            .ok_or_else(|| DaemonError::BadRequest("info_hash not found in generation".into()))
    }

    pub fn get_by_entity_id(&self, entity_id: u32) -> Result<Option<ContentRecord>, DaemonError> {
        if entity_id == 0 {
            return Ok(None);
        }
        if let Some(rec) = self.l0_catalog.read().get_by_entity_id(entity_id) {
            return Ok(Some(rec));
        }
        Ok(self.catalog.get_by_entity_id(entity_id)?)
    }

    pub fn find_by_canonical(
        &self,
        ct: u8,
        source: &str,
        id: &str,
    ) -> Result<Option<ContentRecord>, DaemonError> {
        if let Some(rec) = self.l0_catalog.read().find_by_canonical(ct, source, id) {
            return Ok(Some(rec));
        }
        if let Some(rec) = self.catalog.find_by_key(ct, source, id)? {
            if let Some(ov) = self.l0_catalog.read().get_by_entity_id(rec.entity_id) {
                if ov.source == source
                    && ov.id == id
                    && (ct == 0 || ov.content_type == ct || ov.content_type == 0)
                {
                    return Ok(Some(ov));
                }
                return Ok(None);
            }
            return Ok(Some(rec));
        }
        Ok(None)
    }

    pub fn find_by_alt_id(
        &self,
        ct: u8,
        attr_source: &str,
        attr_val: &str,
    ) -> Result<Vec<ContentRecord>, DaemonError> {
        let l0 = self.l0_catalog.read();
        let mut out = l0.find_by_alt_id(ct, attr_source, attr_val);
        let mut seen: HashSet<u32> = out.iter().map(|r| r.entity_id).collect();
        for rec in self.catalog.find_by_alt_id(ct, attr_source, attr_val)? {
            if seen.contains(&rec.entity_id) || l0.contains_entity_id(rec.entity_id) {
                continue;
            }
            seen.insert(rec.entity_id);
            out.push(rec);
        }
        Ok(out)
    }

    /// Resolve every verified catalog entity matching `(ct, source, id)` by
    /// canonical key or alternate identifier (e.g. IMDb/TVDB mapped to multiple
    /// TMDB records), deduplicated and ordered deterministically by entity_id.
    pub fn resolve_entities(
        &self,
        ct: u8,
        source: &str,
        id: &str,
    ) -> Result<Vec<ContentRecord>, DaemonError> {
        const ALL_CONTENT_TYPES: [u8; 12] = [0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11];
        let probe_cts: &[u8] = if ct == 0 {
            &ALL_CONTENT_TYPES
        } else {
            std::slice::from_ref(&ct)
        };
        let mut out = Vec::new();
        let mut seen = HashSet::new();
        for &probe_ct in probe_cts {
            if let Some(rec) = self.find_by_canonical(probe_ct, source, id)? {
                if seen.insert(rec.entity_id) {
                    out.push(rec);
                }
            }
            for rec in self.find_by_alt_id(probe_ct, source, id)? {
                if seen.insert(rec.entity_id) {
                    out.push(rec);
                }
            }
        }
        out.sort_unstable_by_key(|r| r.entity_id);
        Ok(out)
    }

    pub fn handle_catalog_upsert(
        &self,
        req: CatalogUpsertRequest,
    ) -> Result<CatalogUpsertResponse, DaemonError> {
        let source = req.source.trim().to_string();
        let id = req.id.trim().to_string();
        if source.is_empty() || id.is_empty() {
            return Err(DaemonError::BadRequest(
                "catalog upsert requires non-empty source and id".into(),
            ));
        }
        let mut existing_eid = self
            .catalog
            .find_by_key(req.content_type, &source, &id)?
            .map(|r| r.entity_id)
            .unwrap_or(0);
        if existing_eid == 0 && req.content_type == 0 {
            for probe_ct in [1u8, 2u8] {
                if let Some(r) = self.catalog.find_by_key(probe_ct, &source, &id)? {
                    existing_eid = r.entity_id;
                    break;
                }
            }
        }
        let alt_identifiers: Vec<(String, String)> = req
            .alt_identifiers
            .into_iter()
            .filter_map(|a| {
                let s = a.source.trim().to_string();
                let v = a.id.trim().to_string();
                if s.is_empty() || v.is_empty() {
                    None
                } else {
                    Some((s, v))
                }
            })
            .collect();
        let rec = ContentRecord {
            entity_id: existing_eid,
            content_type: req.content_type,
            year: req.release_year,
            adult: req.adult,
            source,
            id,
            title: req.title,
            original_title: req.original_title,
            strict_title_hashes: Vec::new(),
            family_hashes: Vec::new(),
            alt_identifiers,
        };
        let titles = (rec.title.clone(), rec.original_title.clone());
        let _writer = self.l0_writer.lock();
        let (entity_id, previous) = {
            let mut overlay = self.l0_catalog.write();
            let known_id = match rec.entity_id {
                0 => overlay
                    .by_canonical
                    .get(&(rec.content_type, rec.source.clone(), rec.id.clone()))
                    .copied()
                    .unwrap_or(0),
                id => id,
            };
            let previous = match overlay.get_by_entity_id(known_id) {
                None if known_id != 0 => self.catalog.get_by_entity_id(known_id)?,
                live => live,
            };
            (overlay.upsert(rec)?, previous)
        };
        // Live documents are indexed under their entity's titles.
        if previous.is_some_and(|p| (p.title, p.original_title) != titles) {
            for doc_id in self.search.l0.lookup_entity(entity_id) {
                if let Some(doc) = self.search.l0.shared_doc(doc_id) {
                    let terms = self.live_terms(&doc, &parse_release_name(&doc.name))?;
                    self.search.l0.set_terms(doc_id, terms);
                }
            }
        }
        Ok(CatalogUpsertResponse {
            ok: true,
            entity_id,
        })
    }

    fn hydrate_catalog_fields(&self, entity_id: u32) -> Result<HydratedCatalogFields, DaemonError> {
        if entity_id == 0 {
            return Ok(HydratedCatalogFields::default());
        }
        if let Some(rec) = self.get_by_entity_id(entity_id)? {
            let content_source = (!rec.source.is_empty()).then_some(rec.source);
            let content_id = (!rec.id.is_empty()).then_some(rec.id);
            let content_title = (!rec.title.is_empty()).then_some(rec.title);
            let alt_identifiers = rec
                .alt_identifiers
                .into_iter()
                .filter(|(s, v)| !s.is_empty() && !v.is_empty())
                .map(|(source, id)| CatalogAltIdentifier { source, id })
                .collect();
            return Ok(HydratedCatalogFields {
                content_source,
                content_id,
                content_title,
                alt_identifiers,
                year: rec.year,
            });
        }
        Ok(HydratedCatalogFields::default())
    }

    /// Apply the same structured filters to base postings and live replacements.
    /// Episode facets use these exact predicates as well.
    fn read_filters<'a>(
        &'a self,
        clauses: &'a [FilterClause],
        tv: Option<(u16, Option<u16>)>,
        tier: PolicyTier,
        require_v1: bool,
        min_seeders: Option<u32>,
    ) -> Result<ReadFilters<'a>, DaemonError> {
        let mut mask = (!clauses.is_empty()).then(|| {
            self.search
                .build_filter_bitmap(clauses, self.policy.snapshot().bitmap_for(tier))
        });
        if let Some((s, ep)) = tv {
            mask = Some(self.search.tv_mask(s, ep, mask.as_ref())?);
        }
        Ok(ReadFilters {
            mask,
            clauses,
            tv,
            engine: self,
            require_v1,
            min_seeders,
        })
    }

    fn hydrate_ids(
        &self,
        ids: Vec<u32>,
        tier: PolicyTier,
        now: Option<u32>,
        include_files: bool,
    ) -> Result<Vec<DocHit>, DaemonError> {
        let mut docs = Vec::with_capacity(ids.len());
        for d in ids {
            let (sec, ms) = self.fresh_now(now);
            if self.policy.authorize_egress_one(d, tier, sec, ms)? {
                docs.push(self.hydrate_hit(d, 0.0, include_files)?);
            }
        }
        Ok(docs)
    }

    fn hydrate_hit(
        &self,
        doc_id: u32,
        score: f32,
        include_files: bool,
    ) -> Result<DocHit, DaemonError> {
        let l0_ov = self.search.l0.shared_doc(doc_id);
        let base = self.core.metas().get(doc_id as usize);
        if base.is_none() && l0_ov.is_none() {
            return Err(DaemonError::Internal(format!(
                "missing dynamic L0 doc {doc_id}"
            )));
        }
        let swarm_auth_override = self.swarm_auth_overrides.read().get(doc_id);
        let mut meta = base.copied().unwrap_or_default();
        let mut is_anime = meta.is_anime();
        let mut video_3d = meta.video_3d();
        let mut video_source = meta.source();
        let mut video_codec = meta.codec();
        if let Some(ref ov) = l0_ov {
            meta.content_type = ov.content_type;
            meta.resolution = ov.resolution;
            meta.entity_id = ov.entity_id;
            meta.year = ov.year;
            meta.published_epoch = ov.published_epoch;
            meta.created_epoch = ov.created_epoch;
            is_anime = ov.is_anime;
            video_3d = ov.video_3d;
            video_source = ov.video_source;
            video_codec = ov.video_codec;
            if ov.size_bytes > 0 {
                meta.size_bytes = ov.size_bytes;
            }
            if ov.files_count > 0 {
                meta.files_count = ov.files_count;
            }
        }
        let (v1, v2) = match &l0_ov {
            Some(ov) if base.is_none() => (ov.info_hash_v1, ov.info_hash_v2),
            _ => self.hash_dir.get_hashes_for_doc(doc_id),
        };
        let magnet_xt = if let Some(h1) = v1 {
            InfoHash::V1(h1).to_magnet_xt()
        } else if let Some(h2) = v2 {
            InfoHash::V2(h2).to_magnet_xt()
        } else {
            String::new()
        };
        let sw = self.swarm.read(doc_id)?;
        let HydratedCatalogFields {
            content_source,
            content_id,
            content_title,
            alt_identifiers,
            year: catalog_year,
        } = self.hydrate_catalog_fields(meta.entity_id)?;
        let (episodes_json, release_group, base_auth, base_checked_at) = if let Some(ref ov) = l0_ov
        {
            (
                ov.episodes_json.clone(),
                ov.release_group.clone(),
                ov.seeders_authoritative,
                ov.tracker_checked_at,
            )
        } else if let Some(ref extras) = self.extras {
            let row: DocExtrasRow = extras.get(doc_id)?;
            (
                row.episodes_json,
                row.release_group,
                row.seeders_authoritative,
                row.tracker_checked_at,
            )
        } else {
            (None, None, false, 0)
        };
        let (seeders_authoritative, tracker_checked_at) =
            swarm_auth_override.unwrap_or((base_auth, base_checked_at));
        let name = match &l0_ov {
            Some(doc) => doc.name.clone(),
            None => self.core.get_name(doc_id)?.to_owned(),
        };
        let files = if !include_files {
            None
        } else if let Some(doc) = l0_ov.filter(|d| base.is_none() || !d.files.is_empty()) {
            Some(
                doc.files
                    .iter()
                    .map(|(path, size, extension)| FileEntryResp {
                        path: path.clone(),
                        size: *size,
                        extension: extension.clone(),
                    })
                    .collect(),
            )
        } else {
            // Partial metadata updates may omit the unchanged base file list.
            Some(
                self.core
                    .hydrate_full(doc_id)?
                    .files
                    .into_iter()
                    .map(|f| FileEntryResp {
                        path: f.path,
                        size: f.size,
                        extension: f.ext,
                    })
                    .collect(),
            )
        };
        Ok(DocHit {
            doc_id,
            score,
            info_hash_v1: v1.map(|h| encode_hex(&h)),
            info_hash_v2: v2.map(|h| encode_hex(&h)),
            magnet_xt,
            name,
            size_bytes: meta.size_bytes,
            content_type: meta.content_type,
            resolution: meta.resolution,
            is_anime,
            video_3d,
            video_source,
            video_codec,
            entity_id: meta.entity_id,
            content_source,
            content_id,
            content_title,
            alt_identifiers,
            year: if meta.year != 0 {
                meta.year
            } else {
                catalog_year
            },
            published_epoch: meta.published_epoch,
            created_epoch: meta.created_epoch,
            files_count: meta.files_count,
            episodes_json,
            release_group,
            seeders: sw.seeders,
            leechers: sw.leechers,
            seeders_authoritative,
            tracker_checked_at,
            peak_seeders: sw.peak_seeders,
            checked_epoch_min: sw.checked_epoch_min,
            files,
        })
    }

    pub fn handle_search(&self, req: SearchRequest) -> Result<SearchResponse, DaemonError> {
        let tier = parse_tier(&req.tier)?;
        let mode = parse_mode(&req.mode)?;
        let limit = req.limit.clamp(1, 500);
        let now_s = self.effective_now_sec(req.now_epoch);
        let now_m = now_epoch_ms();
        self.policy.lease().check(now_m)?;

        let filters = self.read_filters(
            &req.any_clauses,
            req.tv_season.map(|s| (s, req.tv_episode)),
            tier,
            req.require_v1,
            req.min_seeders,
        )?;
        let live = |doc: &L0Doc| filters.matches_l0(doc);
        let doc = |id| filters.matches_doc(id);
        let l0_pred: Option<&dyn Fn(&L0Doc) -> bool> = filters.mask.as_ref().map(|_| &live as _);
        let doc_pred: Option<&dyn Fn(u32) -> bool> =
            (req.require_v1 || req.min_seeders.is_some()).then_some(&doc);

        let scored = self.search.search_text_filtered(
            &req.query,
            if req.tv_season.is_some() {
                QueryMode::And
            } else {
                mode
            },
            filters.mask.as_ref(),
            l0_pred,
            doc_pred,
            &self.policy,
            tier,
            &self.core,
            limit,
            now_s,
            now_m,
        )?;

        let mut docs = Vec::with_capacity(scored.len());
        for sd in scored {
            let (egress_s, egress_m) = self.fresh_now(req.now_epoch);
            if !self
                .policy
                .authorize_egress_one(sd.doc_id, tier, egress_s, egress_m)?
            {
                continue;
            }
            docs.push(self.hydrate_hit(sd.doc_id, sd.score, req.include_files)?);
        }

        let (total_facets, ct_facets, res_facets) = if req.include_facets {
            let (facet_s, facet_m) = self.fresh_now(req.now_epoch);
            let (ct, res, tot) = self.search.text_facet_counts_filtered(
                &req.query,
                filters.mask.as_ref(),
                l0_pred,
                doc_pred,
                &self.policy,
                tier,
                self.core.facet_bytes(),
                facet_s,
                facet_m,
            )?;
            (Some(tot), Some(ct), Some(res))
        } else {
            (None, None, None)
        };

        Ok(SearchResponse {
            docs,
            total_facets,
            ct_facets,
            res_facets,
        })
    }

    pub fn handle_lookup(&self, req: LookupRequest) -> Result<LookupResponse, DaemonError> {
        let tier = parse_tier(&req.tier)?;
        let limit = req.limit.clamp(1, 500);
        let now_s = self.effective_now_sec(req.now_epoch);
        let now_m = now_epoch_ms();
        self.policy.lease().check(now_m)?;

        let mut entity_ids: Vec<u32> = if req.entity_id != 0 {
            vec![req.entity_id]
        } else {
            Vec::new()
        };
        let mut entity_found = !entity_ids.is_empty();
        let mut effective_ct = req.content_type;
        let explicit_titles = req.titles;
        let mut fallback_entities: Vec<FallbackEntitySpec> = Vec::new();
        struct ResolvedTitleSig {
            toks: Vec<String>,
            strict: u64,
            family: u64,
        }
        struct ResolvedEntityMeta {
            sigs: Vec<ResolvedTitleSig>,
            year: u16,
            content_type: u8,
        }
        let mut resolved_meta: Vec<ResolvedEntityMeta> = Vec::new();
        if entity_ids.is_empty() && !req.content_id.is_empty() {
            let src = if req.content_source.is_empty() {
                "tmdb"
            } else {
                req.content_source.as_str()
            };
            let resolved = self.resolve_entities(effective_ct, src, &req.content_id)?;
            if !resolved.is_empty() {
                entity_found = true;
                let collect_titles = !req.linked_only && explicit_titles.is_empty();
                let mut common_ct: Option<u8> = None;
                let mut mixed_ct = false;
                for rec in resolved {
                    entity_ids.push(rec.entity_id);
                    if rec.content_type != 0 {
                        match common_ct {
                            None => common_ct = Some(rec.content_type),
                            Some(c) if c != rec.content_type => mixed_ct = true,
                            _ => {}
                        }
                    }
                    let mut rec_title_sigs = Vec::with_capacity(2);
                    if !rec.title.is_empty() {
                        let (sh, fh) = title_hashes_from_str(&rec.title);
                        rec_title_sigs.push(ResolvedTitleSig {
                            toks: tokenize_alnum(&rec.title),
                            strict: sh,
                            family: fh,
                        });
                    }
                    if !rec.original_title.is_empty() {
                        let ot = tokenize_alnum(&rec.original_title);
                        let (sh, fh) = title_hashes_from_str(&rec.original_title);
                        if !rec_title_sigs.iter().any(|s| s.toks == ot) {
                            rec_title_sigs.push(ResolvedTitleSig {
                                toks: ot,
                                strict: sh,
                                family: fh,
                            });
                        }
                    }
                    resolved_meta.push(ResolvedEntityMeta {
                        sigs: rec_title_sigs,
                        year: rec.year,
                        content_type: rec.content_type,
                    });
                    if collect_titles {
                        let year_compatible =
                            req.year == 0 || rec.year == 0 || rec.year.abs_diff(req.year) <= 1;
                        if year_compatible {
                            let mut ent_titles = Vec::with_capacity(2);
                            if !rec.title.is_empty() {
                                ent_titles.push(rec.title);
                            }
                            if !rec.original_title.is_empty()
                                && !ent_titles.iter().any(|t| t == &rec.original_title)
                            {
                                ent_titles.push(rec.original_title);
                            }
                            if !ent_titles.is_empty() {
                                fallback_entities.push(FallbackEntitySpec {
                                    titles: ent_titles,
                                    year: if rec.year != 0 { rec.year } else { req.year },
                                    content_type: if rec.content_type != 0 {
                                        rec.content_type
                                    } else {
                                        effective_ct
                                    },
                                });
                            }
                        }
                    }
                }
                if effective_ct == 0 && !mixed_ct {
                    if let Some(c) = common_ct {
                        effective_ct = c;
                    }
                }
            }
        }
        if !req.linked_only && !explicit_titles.is_empty() {
            if resolved_meta.is_empty() {
                fallback_entities.push(FallbackEntitySpec {
                    titles: explicit_titles,
                    year: req.year,
                    content_type: effective_ct,
                });
            } else {
                // Pair each explicit title strictly with the matching resolved entity's
                // (year, content_type) using exact/article-elided/family title signatures
                // so ambiguous multi-entity IDs never borrow another entity's year,
                // even when a caller also supplied req.year.
                let mut distinct_pairs: Vec<(u16, u8)> = Vec::new();
                for rm in &resolved_meta {
                    if req.year != 0 && rm.year != 0 && rm.year.abs_diff(req.year) > 1 {
                        continue;
                    }
                    let yr = if rm.year != 0 { rm.year } else { req.year };
                    let pair = (
                        yr,
                        if rm.content_type != 0 {
                            rm.content_type
                        } else {
                            effective_ct
                        },
                    );
                    if !distinct_pairs.contains(&pair) {
                        distinct_pairs.push(pair);
                    }
                }
                for title in explicit_titles {
                    let toks = tokenize_alnum(&title);
                    let (sh, fh) = title_hashes_from_str(&title);
                    let mut matched_any_entity = false;
                    let mut matched_pairs: Vec<(u16, u8)> = Vec::new();
                    for rm in &resolved_meta {
                        let matches_ent = rm.sigs.iter().any(|sig| {
                            (!toks.is_empty() && sig.toks == toks)
                                || (sh != 0 && sh == sig.strict)
                                || (fh != 0 && toks.len() >= 2 && fh == sig.family)
                        });
                        if matches_ent {
                            matched_any_entity = true;
                            if req.year != 0 && rm.year != 0 && rm.year.abs_diff(req.year) > 1 {
                                continue;
                            }
                            let yr = if rm.year != 0 { rm.year } else { req.year };
                            let pair = (
                                yr,
                                if rm.content_type != 0 {
                                    rm.content_type
                                } else {
                                    effective_ct
                                },
                            );
                            if !matched_pairs.contains(&pair) {
                                matched_pairs.push(pair);
                            }
                        }
                    }
                    let pairs = if matched_any_entity {
                        // Matched a specific resolved entity by title: honor ONLY its
                        // year-compatible pairs (empty if req.year contradicted it).
                        matched_pairs
                    } else if distinct_pairs.len() == 1 {
                        distinct_pairs.clone()
                    } else {
                        // Multiple resolved entities have different (year, type) pairs
                        // and this explicit title matches none of them — abstain rather
                        // than cross-pairing it with an unrelated entity's year.
                        Vec::new()
                    };
                    for (yr, ct) in pairs {
                        fallback_entities.push(FallbackEntitySpec {
                            titles: vec![title.clone()],
                            year: yr,
                            content_type: ct,
                        });
                    }
                }
            }
        }

        let season_ep = req.season.map(|s| (s, req.episode));
        let v1_closure = |doc_id: u32| self.has_v1_hash(doc_id);
        let doc_pred: Option<&dyn Fn(u32) -> bool> = if req.require_v1 {
            Some(&v1_closure)
        } else {
            None
        };
        let (linked_ids, unlinked_ids) = self.search.lookup_entities_with_fallback_filtered(
            &entity_ids,
            if req.linked_only {
                &[]
            } else {
                &fallback_entities
            },
            effective_ct,
            season_ep,
            doc_pred,
            &self.policy,
            tier,
            &self.core,
            limit,
            now_s,
            now_m,
        )?;

        Ok(LookupResponse {
            linked: self.hydrate_ids(linked_ids, tier, req.now_epoch, req.include_files)?,
            unlinked: self.hydrate_ids(unlinked_ids, tier, req.now_epoch, req.include_files)?,
            entity_found,
        })
    }

    pub fn handle_rss(&self, req: RssRequest) -> Result<RssResponse, DaemonError> {
        let tier = parse_tier(&req.tier)?;
        let limit = req.limit.clamp(1, 500);
        let now_s = self.effective_now_sec(req.now_epoch);
        let now_m = now_epoch_ms();
        self.policy.lease().check(now_m)?;
        let ct_opt = req.content_type.filter(|&c| c != CT_UNKNOWN);

        let filters = self.read_filters(
            &req.any_clauses,
            None,
            tier,
            req.require_v1,
            req.min_seeders,
        )?;
        let live = |doc: &L0Doc| filters.matches_l0(doc);
        let doc = |id| filters.matches_doc(id);
        let l0_pred: Option<&dyn Fn(&L0Doc) -> bool> = filters.mask.as_ref().map(|_| &live as _);
        let doc_pred: Option<&dyn Fn(u32) -> bool> =
            (req.require_v1 || req.min_seeders.is_some()).then_some(&doc);
        let doc_ids = self.search.browse_newest_filtered(
            ct_opt,
            filters.mask.as_ref(),
            l0_pred,
            doc_pred,
            &self.policy,
            tier,
            self.core.metas(),
            limit,
            req.offset,
            now_s,
            now_m,
        )?;
        let docs = self.hydrate_ids(doc_ids, tier, req.now_epoch, req.include_files)?;
        let total_count = if req.include_total {
            let (count_s, count_m) = self.fresh_now(req.now_epoch);
            Some(self.search.count_browse_filtered(
                ct_opt,
                filters.mask.as_ref(),
                l0_pred,
                doc_pred,
                &self.policy,
                tier,
                count_s,
                count_m,
            )?)
        } else {
            None
        };
        Ok(RssResponse { docs, total_count })
    }

    pub fn handle_dashstats(
        &self,
        req: DashstatsRequest,
    ) -> Result<DashstatsResponse, DaemonError> {
        let tier = parse_tier(&req.tier)?;
        let now_s = self.effective_now_sec(req.now_epoch);
        let now_m = now_epoch_ms();
        self.policy.lease().check(now_m)?;
        let (movies_30d, movies_linked_30d, tv_30d, tv_linked_30d) =
            self.search
                .dashstats_30d(now_s, &self.policy, tier, self.core.metas(), now_m)?;
        Ok(DashstatsResponse {
            movies_30d,
            movies_linked_30d,
            tv_30d,
            tv_linked_30d,
        })
    }

    pub fn handle_substring(&self, req: SubstringRequest) -> Result<RssResponse, DaemonError> {
        let tier = parse_tier(&req.tier)?;
        let limit = req.limit.clamp(1, 500);
        let now_s = self.effective_now_sec(req.now_epoch);
        let now_m = now_epoch_ms();
        self.policy.lease().check(now_m)?;
        let after_bytes: Option<Vec<u8>> = match req.after_info_hash.as_deref() {
            Some(raw) if !raw.trim().is_empty() => match parse_info_hash_hex(raw.trim()) {
                Some(InfoHash::V1(h)) => Some(h.to_vec()),
                Some(InfoHash::V2(h)) => Some(h.to_vec()),
                None => {
                    return Err(DaemonError::BadRequest(
                        "invalid after_info_hash hex".into(),
                    ))
                }
            },
            _ => None,
        };
        let doc_ids = if req.hash_order || after_bytes.is_some() {
            const SUBSTRING_HASH_ORDER_MAX_SCAN: usize = 100_000;
            self.search.search_substring_hash_ordered(
                &req.substring,
                after_bytes.as_deref(),
                |d| self.primary_hash_bytes(d),
                SUBSTRING_HASH_ORDER_MAX_SCAN,
                &self.policy,
                tier,
                &self.core,
                limit,
                now_s,
                now_m,
            )?
        } else {
            self.search.search_substring(
                &req.substring,
                &self.policy,
                tier,
                &self.core,
                limit,
                now_s,
                now_m,
            )?
        };
        let docs = self.hydrate_ids(doc_ids, tier, req.now_epoch, req.include_files)?;
        Ok(RssResponse {
            docs,
            total_count: None,
        })
    }

    pub fn handle_hydrate(&self, req: HydrateRequest) -> Result<RssResponse, DaemonError> {
        let tier = parse_tier(&req.tier)?;
        let now_m = now_epoch_ms();
        self.policy.lease().check(now_m)?;

        let mut targets: Vec<u32> = Vec::with_capacity(req.doc_ids.len() + req.info_hashes.len());
        for d in req.doc_ids {
            if (d as usize) < self.core.num_docs
                || ((d as usize) < self.policy.max_docs && self.search.l0.shared_doc(d).is_some())
            {
                targets.push(d);
            }
        }
        for raw in &req.info_hashes {
            if let Some(ih) = parse_info_hash_hex(raw) {
                if let Some(d) = self.lookup_hash_any(&ih) {
                    targets.push(d);
                }
            }
        }
        let docs = self.hydrate_ids(targets, tier, req.now_epoch, true)?;
        Ok(RssResponse {
            docs,
            total_count: None,
        })
    }

    pub fn handle_hash_lookup(
        &self,
        req: HashLookupRequest,
    ) -> Result<HashLookupResponse, DaemonError> {
        let tier = parse_tier(&req.tier)?;
        let now_m = now_epoch_ms();
        self.policy.lease().check(now_m)?;

        let ih = parse_info_hash_hex(&req.info_hash)
            .ok_or_else(|| DaemonError::BadRequest("invalid info_hash hex".into()))?;
        let Some(doc_id) = self.lookup_hash_any(&ih) else {
            return Ok(HashLookupResponse {
                found: false,
                doc_id: None,
                info_hash_v1: None,
                info_hash_v2: None,
                magnet_xt: None,
                eligible: false,
            });
        };
        let (egress_s, egress_m) = self.fresh_now(req.now_epoch);
        let eligible = self
            .policy
            .authorize_egress_one(doc_id, tier, egress_s, egress_m)?;
        let (v1, v2) = self.doc_hashes_any(doc_id);
        let magnet_xt = if let Some(h1) = v1 {
            Some(InfoHash::V1(h1).to_magnet_xt())
        } else {
            v2.map(|h2| InfoHash::V2(h2).to_magnet_xt())
        };
        Ok(HashLookupResponse {
            found: true,
            doc_id: Some(doc_id),
            info_hash_v1: v1.map(|h| encode_hex(&h)),
            info_hash_v2: v2.map(|h| encode_hex(&h)),
            magnet_xt,
            eligible,
        })
    }

    /// Authenticated internal sync resolver: maps hex infohashes to internal `doc_id`s
    /// WITHOUT requiring or renewing the public governance lease, so the sync worker can
    /// replay pending revocations while public reads remain strictly fail-closed.
    pub fn handle_sync_resolve(
        &self,
        req: SyncResolveRequest,
    ) -> Result<SyncResolveResponse, DaemonError> {
        let mut docs = HashMap::with_capacity(req.info_hashes.len());
        for raw in req.info_hashes {
            let ih = parse_info_hash_hex(&raw)
                .ok_or_else(|| DaemonError::BadRequest(format!("invalid info_hash hex: {raw}")))?;
            docs.insert(raw, self.lookup_hash_any(&ih));
        }
        Ok(SyncResolveResponse { docs })
    }

    pub fn handle_policy_revoke(
        &self,
        req: PolicyRevokeRequest,
    ) -> Result<PolicyRevokeResponse, DaemonError> {
        let doc_id = self.resolve_doc_id(req.doc_id, req.info_hash.as_deref())?;
        let reason = parse_revoke_reason(&req.reason)?;
        self.policy
            .revoke_immediate(doc_id, reason, req.pg_lsn, req.sync)?;
        Ok(PolicyRevokeResponse {
            ok: true,
            doc_id,
            pg_lsn: req.pg_lsn,
        })
    }

    pub fn handle_policy_lease(
        &self,
        req: PolicyLeaseRequest,
    ) -> Result<PolicyLeaseResponse, DaemonError> {
        let until = if req.ttl_ms == 0 {
            self.policy.lease().expire_now_at(req.pg_lsn);
            0
        } else {
            if let Some(expected_gen) = req.expected_generation_id {
                if self.generation_id != expected_gen {
                    self.policy.lease().expire_now();
                    return Err(DaemonError::BadRequest(format!(
                        "generation mismatch on lease renewal: actual {} != expected {}",
                        self.generation_id, expected_gen
                    )));
                }
            }
            if let Some(min_wal_lsn) = req.expected_min_wal_lsn {
                let actual_wal = self.policy.durable_wal_lsn();
                if actual_wal < min_wal_lsn {
                    self.policy.lease().expire_now();
                    return Err(DaemonError::BadRequest(format!(
                        "policy WAL rollback on lease renewal: actual {} < expected_min {}",
                        actual_wal, min_wal_lsn
                    )));
                }
            }
            let u = now_epoch_ms().saturating_add(req.ttl_ms);
            if !self.policy.lease().renew(req.pg_lsn, u) {
                return Err(DaemonError::BadRequest(format!(
                    "stale pg_lsn {} rejected by governance lease fence",
                    req.pg_lsn
                )));
            }
            u
        };
        Ok(PolicyLeaseResponse {
            ok: true,
            pg_lsn: self.policy.lease().applied_lsn(),
            lease_until_ms: until,
        })
    }

    fn current_swarm_auth(&self, doc_id: u32) -> Result<(bool, u32), DaemonError> {
        if let Some(ov) = self.swarm_auth_overrides.read().get(doc_id) {
            return Ok(ov);
        }
        if let Some(l0) = self.search.l0.shared_doc(doc_id) {
            return Ok((l0.seeders_authoritative, l0.tracker_checked_at));
        }
        if (doc_id as usize) < self.core.num_docs {
            if let Some(ref extras) = self.extras {
                let row = extras.get(doc_id)?;
                return Ok((row.seeders_authoritative, row.tracker_checked_at));
            }
        }
        Ok((false, 0))
    }

    pub fn handle_swarm_update(
        &self,
        req: SwarmUpdateRequest,
    ) -> Result<SwarmUpdateResponse, DaemonError> {
        // Serialize watermark checks with both WAL writes. An older observation
        // must not replace the authority of a newer count, including within a batch.
        let _writer = self.swarm_writer.lock();
        let mut checked = HashMap::with_capacity(req.updates.len());
        let mut updates = Vec::with_capacity(req.updates.len());
        let mut auth_updates: Vec<(u32, bool, u32)> = Vec::new();
        let mut pending_auth: HashMap<u32, (bool, u32)> = HashMap::new();
        for item in req.updates {
            let doc_id = self.resolve_doc_id(item.doc_id, item.info_hash.as_deref())?;
            let previous = match checked.get(&doc_id) {
                Some(&minute) => minute,
                None => self.swarm.read(doc_id)?.checked_epoch_min,
            };
            // A full PostgreSQL fallback snapshot explicitly clears tracker
            // authority and its timestamp. Carry forward the ordering watermark
            // so the replacement counts survive stale-write checks and replay.
            let minute = if item.checked_epoch_min == 0
                && item.seeders_authoritative == Some(false)
                && item.tracker_checked_at == Some(0)
            {
                previous
            } else if item.checked_epoch_min < previous {
                continue;
            } else {
                item.checked_epoch_min
            };
            if item.seeders_authoritative.is_some() || item.tracker_checked_at.is_some() {
                let (cur_auth, cur_checked) = if let Some(&prev) = pending_auth.get(&doc_id) {
                    prev
                } else {
                    self.current_swarm_auth(doc_id)?
                };
                if item
                    .tracker_checked_at
                    .is_some_and(|ts| ts != 0 && ts < cur_checked)
                {
                    continue;
                }
                let next_auth = item.seeders_authoritative.unwrap_or(cur_auth);
                let next_checked = item.tracker_checked_at.unwrap_or(cur_checked);
                pending_auth.insert(doc_id, (next_auth, next_checked));
                auth_updates.push((doc_id, next_auth, next_checked));
            }
            checked.insert(doc_id, minute);
            updates.push(SwarmUpdate {
                doc_id,
                seeders: item.seeders,
                leechers: item.leechers,
                checked_epoch_min: minute,
                tracker_id: item.tracker_id,
            });
        }
        let seq = self.swarm.update_batch_durable(&updates, req.sync)?;
        if !auth_updates.is_empty() {
            self.swarm_auth_overrides.write().set_batch(&auth_updates)?;
        }
        Ok(SwarmUpdateResponse {
            ok: true,
            seq,
            applied: updates.len(),
        })
    }

    pub fn handle_swarm_select_stale(
        &self,
        req: SwarmSelectStaleRequest,
    ) -> Result<SwarmSelectStaleResponse, DaemonError> {
        let now_m = now_epoch_ms();
        self.policy.lease().check(now_m)?;
        let now_min = req.now_epoch_min.unwrap_or_else(|| now_epoch_sec() / 60);
        let limit = req.limit.clamp(1, 50_000);
        let snap = self.policy.snapshot();
        let doc_ids = self.swarm.select_stale(
            now_min,
            req.min_age_min,
            limit,
            &snap.payload_eligible,
            &snap.base_eligible,
        );
        let mut items = Vec::with_capacity(doc_ids.len());
        for d in doc_ids {
            if let Some(h1) = self.hash_dir.get_v1_for_doc(d) {
                let sw = self.swarm.read(d)?;
                items.push(StaleSwarmItem {
                    doc_id: d,
                    info_hash_v1: encode_hex(&h1),
                    checked_epoch_min: sw.checked_epoch_min,
                });
            }
        }
        Ok(SwarmSelectStaleResponse { items })
    }

    pub fn handle_swarm_checkpoint(&self) -> Result<serde_json::Value, DaemonError> {
        let seq = self.swarm.checkpoint()?;
        self.swarm_auth_overrides.write().compact()?;
        Ok(serde_json::json!({ "ok": true, "checkpoint_seq": seq }))
    }

    pub fn handle_l0_upsert(&self, req: L0UpsertRequest) -> Result<L0UpsertResponse, DaemonError> {
        let _writer = self.l0_writer.lock();
        let mut batch = Vec::with_capacity(req.docs.len());
        let mut assigned_ids = Vec::with_capacity(req.docs.len());
        for item in req.docs {
            let v1_opt = match item.info_hash_v1.as_deref() {
                Some(raw) if !raw.is_empty() => match parse_info_hash_hex(raw) {
                    Some(InfoHash::V1(h)) => Some(h),
                    _ => {
                        return Err(DaemonError::BadRequest(format!(
                            "invalid info_hash_v1: {raw}"
                        )))
                    }
                },
                _ => None,
            };
            let v2_opt = match item.info_hash_v2.as_deref() {
                Some(raw) if !raw.is_empty() => match parse_info_hash_hex(raw) {
                    Some(InfoHash::V2(h)) => Some(h),
                    _ => {
                        return Err(DaemonError::BadRequest(format!(
                            "invalid info_hash_v2: {raw}"
                        )))
                    }
                },
                _ => None,
            };

            let doc_id = if let Some(d) = item.doc_id {
                if (d as usize) >= self.policy.max_docs {
                    return Err(DaemonError::BadRequest(format!(
                        "doc_id {} out of range (max_docs={})",
                        d, self.policy.max_docs
                    )));
                }
                if (d as usize) >= self.core.num_docs
                    && self.search.l0.shared_doc(d).is_none()
                    && v1_opt.is_none()
                    && v2_opt.is_none()
                {
                    return Err(DaemonError::BadRequest(format!(
                        "doc_id {} out of range (num_docs={})",
                        d, self.core.num_docs
                    )));
                }
                d
            } else {
                if v1_opt.is_none() && v2_opt.is_none() {
                    return Err(DaemonError::BadRequest(
                        "doc_id or info_hash_v1/info_hash_v2 required for l0 upsert".into(),
                    ));
                }
                if let Some(d) = v1_opt
                    .and_then(|h| self.hash_dir.get(&InfoHash::V1(h)))
                    .or_else(|| v2_opt.and_then(|h| self.hash_dir.get(&InfoHash::V2(h))))
                {
                    d
                } else {
                    self.search
                        .l0
                        .allocate_or_get_doc_id(
                            self.core.num_docs as u32,
                            self.policy.max_docs as u32,
                            v1_opt,
                            v2_opt,
                        )
                        .map_err(|e| DaemonError::BadRequest(e.to_string()))?
                }
            };

            let mut pr = parse_release_name(&item.name);
            let paths: Vec<&str> = if !item.files.is_empty() {
                item.files.iter().map(|f| f.path.as_str()).collect()
            } else {
                item.file_paths.iter().map(String::as_str).collect()
            };
            let overflow_file_terms = overflow_file_terms(&paths, self.search.term_seed);
            let files: Vec<(String, u64, String)> = if !item.files.is_empty() {
                item.files
                    .into_iter()
                    .take(MAX_L0_FILES)
                    .map(|f| (f.path, f.size, f.extension.to_ascii_lowercase()))
                    .collect()
            } else {
                item.file_paths
                    .into_iter()
                    .take(MAX_L0_FILES)
                    .map(|fp| (fp, 0u64, String::new()))
                    .collect()
            };
            let files_count = if item.files_count > 0 {
                item.files_count
            } else {
                files.len() as u32
            };
            let episodes_json = item
                .episodes_json
                .as_deref()
                .map(str::trim)
                .filter(|s| !s.is_empty() && *s != "{}")
                .map(ToOwned::to_owned);
            let release_group = item
                .release_group
                .as_deref()
                .map(str::trim)
                .filter(|s| !s.is_empty())
                .map(ToOwned::to_owned);
            let json_eps = episodes_json
                .as_deref()
                .map(parse_json_episodes)
                .unwrap_or_default();
            let eps: Vec<EpisodeSpec> = resolve_episodes(&json_eps, &pr.episodes);
            if item.video_3d > 3 {
                return Err(DaemonError::BadRequest(format!(
                    "video_3d {} exceeds supported range 0..=3",
                    item.video_3d
                )));
            }
            if item.video_source > MAX_VIDEO_SOURCE {
                return Err(DaemonError::BadRequest(format!(
                    "video_source {} exceeds supported range 0..={}",
                    item.video_source, MAX_VIDEO_SOURCE
                )));
            }
            if item.video_codec > MAX_VIDEO_CODEC {
                return Err(DaemonError::BadRequest(format!(
                    "video_codec {} exceeds supported range 0..={}",
                    item.video_codec, MAX_VIDEO_CODEC
                )));
            }
            let v3d = if item.video_3d != 0 {
                item.video_3d
            } else if item.is_3d {
                1
            } else {
                0
            };
            assigned_ids.push(doc_id);
            let mut doc = L0Doc {
                doc_id,
                name: item.name,
                content_type: item.content_type,
                resolution: if item.resolution != 0 {
                    item.resolution
                } else {
                    pr.resolution
                },
                is_anime: item.is_anime,
                video_3d: v3d,
                video_source: item.video_source,
                video_codec: item.video_codec,
                entity_id: item.entity_id,
                year: if item.year != 0 { item.year } else { pr.year },
                published_epoch: item.published_epoch,
                created_epoch: item.created_epoch,
                episodes: eps,
                strict_title_hashes: std::mem::take(&mut pr.strict_title_hashes),
                family_hashes: std::mem::take(&mut pr.family_hashes),
                terms: Vec::new(),
                info_hash_v1: v1_opt,
                info_hash_v2: v2_opt,
                size_bytes: item.size_bytes,
                files_count,
                files,
                overflow_file_terms,
                episodes_json,
                release_group,
                seeders_authoritative: item.seeders_authoritative,
                tracker_checked_at: item.tracker_checked_at,
            };
            doc.terms = self.live_terms(&doc, &pr)?;
            batch.push(doc);
        }
        let upserted = self
            .search
            .l0
            .upsert_batch(batch, req.sync)
            .map_err(|e| DaemonError::Internal(e.to_string()))?;
        if !assigned_ids.is_empty() {
            self.swarm_auth_overrides
                .write()
                .clear_present(&assigned_ids)?;
        }
        Ok(L0UpsertResponse {
            ok: true,
            upserted,
            l0_count: self.search.l0.len(),
            l0_wal_bytes: self.search.l0.wal_bytes(),
            doc_ids: assigned_ids,
        })
    }

    pub fn handle_policy_batch(&self, body: &[u8]) -> Result<serde_json::Value, DaemonError> {
        #[derive(Deserialize)]
        struct OpItem {
            op: String,
            #[serde(default)]
            doc_id: Option<u32>,
            #[serde(default)]
            info_hash: Option<String>,
            #[serde(default)]
            reason: String,
            #[serde(default)]
            expires_epoch: u32,
        }
        #[derive(Deserialize)]
        struct Req {
            ops: Vec<OpItem>,
            pg_lsn: u64,
            #[serde(default)]
            expected_generation_id: Option<u64>,
            #[serde(default)]
            expected_min_wal_lsn: Option<u64>,
            #[serde(default = "default_true")]
            sync: bool,
            #[serde(default = "default_true")]
            rebuild_snapshot: bool,
            #[serde(default)]
            now_epoch: Option<u32>,
        }
        let req: Req = serde_json::from_slice(body)
            .map_err(|e| DaemonError::BadRequest(format!("invalid json: {e}")))?;
        if let Some(expected_gen) = req.expected_generation_id {
            if self.generation_id != expected_gen {
                return Err(DaemonError::BadRequest(format!(
                    "generation mismatch on policy batch: actual {} != expected {}",
                    self.generation_id, expected_gen
                )));
            }
        }
        let mut ops = Vec::with_capacity(req.ops.len());
        for it in req.ops {
            let doc_id = self.resolve_doc_id(it.doc_id, it.info_hash.as_deref())?;
            let op = match it.op.as_str() {
                "revoke" => PolicyOp::Revoke {
                    doc_id,
                    reason: parse_revoke_reason(&it.reason)?,
                },
                "unrevoke" => PolicyOp::Unrevoke {
                    doc_id,
                    reason: parse_revoke_reason(&it.reason)?,
                },
                "grant_pub" => PolicyOp::GrantPubApproval { doc_id },
                "revoke_pub" => PolicyOp::RevokePubApproval { doc_id },
                "grant_payload" => PolicyOp::GrantPayloadProof {
                    doc_id,
                    expires_epoch_sec: it.expires_epoch,
                },
                "revoke_payload" => PolicyOp::RevokePayloadProof { doc_id },
                "grant_base" => PolicyOp::GrantBase { doc_id },
                other => {
                    return Err(DaemonError::BadRequest(format!(
                        "unknown policy op: {other}"
                    )))
                }
            };
            ops.push(op);
        }
        let now_s = self.effective_now_sec(req.now_epoch);
        let applied = ops.len();
        self.policy.apply_batch_checked(
            &ops,
            req.pg_lsn,
            req.expected_min_wal_lsn,
            req.sync,
            req.rebuild_snapshot,
            now_s,
        )?;
        Ok(serde_json::json!({ "ok": true, "applied": applied, "pg_lsn": req.pg_lsn }))
    }
}

#[derive(Debug, Deserialize)]
pub struct ReloadRequest {
    #[serde(default)]
    pub pg_lsn: Option<u64>,
    #[serde(default = "default_reload_lease_ttl")]
    pub lease_ttl_ms: u64,
}

fn default_reload_lease_ttl() -> u64 {
    60_000
}

#[derive(Debug, Serialize)]
pub struct ReloadResponse {
    pub ok: bool,
    pub generation_id: u64,
    pub num_docs: usize,
    pub pg_lsn: u64,
}

#[derive(Debug, Serialize)]
pub struct BuildGenerationResponse {
    pub ok: bool,
    pub generation_id: u64,
    pub num_docs: usize,
    pub pg_lsn: u64,
}

/// Lock-free hot-swappable host around `DaemonEngine` backed by `ArcSwap`.
/// Supports empty-volume bootstrap, streaming NDJSON generation builds, and atomic reload.
pub struct EngineHost {
    engine: ArcSwap<DaemonEngine>,
    db_root: PathBuf,
    wal_dir: PathBuf,
    allow_clock_override: bool,
    swap_mu: Mutex<HashMap<u64, u64>>,
    scrub_pending: std::sync::atomic::AtomicBool,
}

impl EngineHost {
    pub fn open_or_init(
        db_root: &Path,
        wal_dir: &Path,
        initial_pg_lsn: u64,
        initial_lease_ttl_ms: u64,
        allow_clock_override: bool,
    ) -> Result<Self, DaemonError> {
        let initialized_empty = !db_root.join("CURRENT.json").exists();
        if initialized_empty {
            build_empty_generation(db_root)?;
        }
        let mut eng = DaemonEngine::open(db_root, wal_dir, initial_pg_lsn, initial_lease_ttl_ms)?;
        if initialized_empty || eng.generation_id == 0 {
            // Unbootstrapped generation 0 must fail closed on data reads until the sync worker
            // completes its initial /v1/generation/build, while /v1/health stays 200 OK.
            eng.policy.lease().expire_now();
        }
        eng.allow_clock_override = allow_clock_override;
        let init_gid = eng.generation_id;
        let init_wal_lsn = eng.policy.durable_wal_lsn();
        let mut high_water = HashMap::new();
        if init_gid != 0 {
            high_water.insert(init_gid, init_wal_lsn);
        }
        Ok(Self {
            engine: ArcSwap::from_pointee(eng),
            db_root: db_root.to_path_buf(),
            wal_dir: wal_dir.to_path_buf(),
            allow_clock_override,
            swap_mu: Mutex::new(high_water),
            scrub_pending: std::sync::atomic::AtomicBool::new(false),
        })
    }

    pub fn from_engine(engine: DaemonEngine, db_root: PathBuf, wal_dir: PathBuf) -> Self {
        let allow_clock_override = engine.allow_clock_override;
        let mut high_water = HashMap::new();
        if engine.generation_id != 0 {
            high_water.insert(engine.generation_id, engine.policy.durable_wal_lsn());
        }
        Self {
            engine: ArcSwap::from_pointee(engine),
            db_root,
            wal_dir,
            allow_clock_override,
            swap_mu: Mutex::new(high_water),
            scrub_pending: std::sync::atomic::AtomicBool::new(false),
        }
    }

    #[inline]
    pub fn load(&self) -> Arc<DaemonEngine> {
        self.engine.load_full()
    }

    pub fn build_and_swap<R: BufRead>(
        &self,
        reader: R,
    ) -> Result<BuildGenerationResponse, DaemonError> {
        let mut high_water = self.swap_mu.lock();
        let cur = self.engine.load();
        let next_gid = cur.generation_id.saturating_add(1).max(1);
        let outcome = build_generation_from_ndjson(reader, &self.db_root, next_gid)?;
        let mut next_eng = DaemonEngine::open(
            &self.db_root,
            &self.wal_dir,
            outcome.pg_lsn,
            outcome.lease_ttl_ms,
        )?;
        next_eng.allow_clock_override = self.allow_clock_override;
        let resp = BuildGenerationResponse {
            ok: true,
            generation_id: next_eng.generation_id,
            num_docs: next_eng.core.num_docs,
            pg_lsn: outcome.pg_lsn,
        };
        high_water.insert(next_eng.generation_id, next_eng.policy.durable_wal_lsn());
        // Freeze the retiring policy plane right before swapping so no concurrent
        // policy batch can acknowledge on the old engine after swap.
        let _ = cur.policy.freeze_for_reload();
        let scrub_all = cur.policy.tombstoned_count() > 0
            || self
                .scrub_pending
                .load(std::sync::atomic::Ordering::Acquire);
        self.engine.store(Arc::new(next_eng));
        drop(cur);
        let wal_res = prune_old_wal_dirs(&self.wal_dir, resp.generation_id, scrub_all);
        let gen_res = if scrub_all {
            // Physical CSAM/delete scrub: remove all retired generation
            // directories immediately rather than keeping MAX_GENERATIONS_TO_KEEP=2.
            prune_old_generations_with_keep(&self.db_root, resp.generation_id, 1)
        } else {
            Ok(())
        };
        if scrub_all {
            let failed = wal_res.is_err() || gen_res.is_err();
            self.scrub_pending
                .store(failed, std::sync::atomic::Ordering::Release);
        }
        Ok(resp)
    }

    pub fn reload(&self, req: ReloadRequest) -> Result<ReloadResponse, DaemonError> {
        let mut high_water = self.swap_mu.lock();
        let cur = self.engine.load();
        // Freeze policy writes on the retiring engine BEFORE reopening from disk
        // so no concurrent policy batch can acknowledge on the old engine and be
        // dropped by the swap.
        let cur_max_lsn = cur.policy.freeze_for_reload();
        if cur.generation_id != 0 {
            let entry = high_water.entry(cur.generation_id).or_insert(0);
            *entry = (*entry).max(cur_max_lsn);
        }
        let pg_lsn = req
            .pg_lsn
            .unwrap_or_else(|| cur.policy.lease().applied_lsn());
        let mut next_eng = match DaemonEngine::open(
            &self.db_root,
            &self.wal_dir,
            pg_lsn,
            req.lease_ttl_ms.max(1_000),
        ) {
            Ok(e) => e,
            Err(e) => {
                cur.policy.unfreeze_after_failed_reload();
                return Err(e);
            }
        };
        let high_lsn = high_water
            .get(&next_eng.generation_id)
            .copied()
            .unwrap_or(0);
        let next_wal_lsn = next_eng.policy.durable_wal_lsn();
        if next_eng.generation_id != 0 && next_wal_lsn < high_lsn {
            // Reloading a generation whose WAL regressed below its historical
            // high-water mark (including repeated reloads after truncation)
            // permanently poisons AND freezes this generation so neither policy
            // writes nor lease renewals nor further reloads can reopen reads
            // until a fresh generation is built and swapped.
            high_water.insert(next_eng.generation_id, u64::MAX);
            next_eng.policy.lease().poison_rollback();
            let _ = next_eng.policy.freeze_for_reload();
        } else if next_eng.generation_id != 0 {
            let entry = high_water.entry(next_eng.generation_id).or_insert(0);
            *entry = (*entry).max(next_wal_lsn);
        }
        next_eng.allow_clock_override = self.allow_clock_override;
        let resp = ReloadResponse {
            ok: true,
            generation_id: next_eng.generation_id,
            num_docs: next_eng.core.num_docs,
            pg_lsn,
        };
        let retry_scrub = self
            .scrub_pending
            .load(std::sync::atomic::Ordering::Acquire);
        self.engine.store(Arc::new(next_eng));
        let wal_res = prune_old_wal_dirs(&self.wal_dir, resp.generation_id, retry_scrub);
        if retry_scrub {
            let gen_res = prune_old_generations_with_keep(&self.db_root, resp.generation_id, 1);
            self.scrub_pending.store(
                wal_res.is_err() || gen_res.is_err(),
                std::sync::atomic::Ordering::Release,
            );
        }
        Ok(resp)
    }
}

fn prune_old_wal_dirs(
    wal_dir: &Path,
    current_gen: u64,
    scrub_all: bool,
) -> Result<(), std::io::Error> {
    let entries = match std::fs::read_dir(wal_dir) {
        Ok(e) => e,
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => return Ok(()),
        Err(e) => {
            eprintln!(
                "dh-tmsd: failed to read WAL directory {} during prune: {}",
                wal_dir.display(),
                e
            );
            return Err(e);
        }
    };
    let mut dirs: Vec<(u64, PathBuf)> = Vec::new();
    let mut last_err: Option<std::io::Error> = None;
    for ent in entries {
        let ent = match ent {
            Ok(e) => e,
            Err(e) => {
                eprintln!("dh-tmsd: error enumerating WAL directory: {}", e);
                last_err = Some(e);
                continue;
            }
        };
        let name = ent.file_name();
        let s = name.to_string_lossy();
        if let Some(hex) = s.strip_prefix("gen-") {
            if let Ok(id) = u64::from_str_radix(hex, 16) {
                if id != current_gen {
                    dirs.push((id, ent.path()));
                }
            }
        }
    }
    dirs.sort_by_key(|(id, _)| *id);
    if scrub_all {
        for (_, path) in dirs {
            if let Err(e) = std::fs::remove_dir_all(&path) {
                eprintln!(
                    "dh-tmsd: failed to scrub retired WAL directory {}: {}",
                    path.display(),
                    e
                );
                last_err = Some(e);
            }
        }
    } else if dirs.len() > 1 {
        let drop_n = dirs.len() - 1;
        for (_, path) in dirs.into_iter().take(drop_n) {
            if let Err(e) = std::fs::remove_dir_all(&path) {
                eprintln!(
                    "dh-tmsd: failed to prune old WAL directory {}: {}",
                    path.display(),
                    e
                );
                last_err = Some(e);
            }
        }
    }
    match last_err {
        Some(e) => Err(e),
        None => Ok(()),
    }
}
