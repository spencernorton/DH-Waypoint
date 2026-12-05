use dh_tms_format::{
    read_varint_u32, write_checked_pod_slice, write_varint_u32, CheckedFileWriter, CheckedMmap,
    FileKind, FormatError,
};
use std::path::{Path, PathBuf};

const FLAG_SEEDERS_AUTH: u8 = 1 << 0;
const FLAG_TRACKER_CHECKED: u8 = 1 << 1;
const FLAG_EPISODES_JSON: u8 = 1 << 2;
const FLAG_RELEASE_GROUP: u8 = 1 << 3;

/// Per-document hydrated extras stored in a compact zero-heap mmap column
/// (`doc_extras_data.bin` + `doc_extras_offsets.bin`). Empty rows take 0 data bytes.
#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct DocExtrasRow {
    pub episodes_json: Option<String>,
    pub release_group: Option<String>,
    pub seeders_authoritative: bool,
    pub tracker_checked_at: u32,
}

impl DocExtrasRow {
    #[inline]
    pub fn is_empty(&self) -> bool {
        !self.seeders_authoritative
            && self.tracker_checked_at == 0
            && self.episodes_json.as_deref().is_none_or(str::is_empty)
            && self.release_group.as_deref().is_none_or(str::is_empty)
    }
}

/// Streaming O(1)-RAM writer for the compact per-doc extras column.
pub struct StreamingDocExtrasWriter {
    dir: PathBuf,
    generation_id: u64,
    data_w: CheckedFileWriter,
    offsets: Vec<u64>,
    cur_off: u64,
    scratch: Vec<u8>,
}

impl StreamingDocExtrasWriter {
    pub fn new(dir: &Path, generation_id: u64, estimated_docs: usize) -> Result<Self, FormatError> {
        Ok(Self {
            dir: dir.to_path_buf(),
            generation_id,
            data_w: CheckedFileWriter::create(
                &dir.join("doc_extras_data.bin"),
                FileKind::DocExtrasData,
                generation_id,
            )?,
            offsets: Vec::with_capacity(estimated_docs + 1),
            cur_off: 0,
            scratch: Vec::with_capacity(128),
        })
    }

    pub fn push_doc(
        &mut self,
        episodes_json: Option<&str>,
        release_group: Option<&str>,
        seeders_authoritative: bool,
        tracker_checked_at: u32,
    ) -> Result<(), FormatError> {
        self.offsets.push(self.cur_off);
        let ep = episodes_json
            .map(str::trim)
            .filter(|s| !s.is_empty() && *s != "{}");
        let rg = release_group.map(str::trim).filter(|s| !s.is_empty());
        if !seeders_authoritative && tracker_checked_at == 0 && ep.is_none() && rg.is_none() {
            return Ok(());
        }

        self.scratch.clear();
        let mut flags = 0u8;
        if seeders_authoritative {
            flags |= FLAG_SEEDERS_AUTH;
        }
        if tracker_checked_at != 0 {
            flags |= FLAG_TRACKER_CHECKED;
        }
        if ep.is_some() {
            flags |= FLAG_EPISODES_JSON;
        }
        if rg.is_some() {
            flags |= FLAG_RELEASE_GROUP;
        }
        self.scratch.push(flags);
        if tracker_checked_at != 0 {
            self.scratch
                .extend_from_slice(&tracker_checked_at.to_le_bytes());
        }
        if let Some(s) = ep {
            let b = s.as_bytes();
            write_varint_u32(&mut self.scratch, b.len() as u32);
            self.scratch.extend_from_slice(b);
        }
        if let Some(s) = rg {
            let b = s.as_bytes();
            write_varint_u32(&mut self.scratch, b.len() as u32);
            self.scratch.extend_from_slice(b);
        }
        self.data_w.write_payload(&self.scratch)?;
        self.cur_off += self.scratch.len() as u64;
        Ok(())
    }

    pub fn finish(mut self, expected_docs: usize) -> Result<u64, FormatError> {
        if self.offsets.len() != expected_docs {
            return Err(FormatError::CorruptPayload(format!(
                "DocExtrasWriter count mismatch: expected={expected_docs}, got={}",
                self.offsets.len()
            )));
        }
        self.offsets.push(self.cur_off);
        let data_bytes = self.data_w.finish(expected_docs as u64, 0, 0)?;
        let off_bytes = write_checked_pod_slice(
            &self.dir.join("doc_extras_offsets.bin"),
            FileKind::DocExtrasOffsets,
            self.generation_id,
            expected_docs as u64,
            0,
            &self.offsets,
        )?;
        Ok(data_bytes + off_bytes)
    }
}

/// Zero-heap mmap reader for per-document extras (`episodes_json`, `release_group`,
/// `seeders_authoritative`, `tracker_checked_at`).
pub struct DocExtrasPlane {
    num_docs: usize,
    data_cm: CheckedMmap,
    offsets_cm: CheckedMmap,
}

impl DocExtrasPlane {
    /// Open `doc_extras_*.bin` if present in `dir`; returns `Ok(None)` for older
    /// generations built before extras support so upgrades stay backward-compatible.
    pub fn open_optional(
        dir: &Path,
        expected_gen: Option<u64>,
        num_docs: usize,
    ) -> Result<Option<Self>, FormatError> {
        let data_path = dir.join("doc_extras_data.bin");
        let off_path = dir.join("doc_extras_offsets.bin");
        if !data_path.exists() && !off_path.exists() {
            return Ok(None);
        }
        let data_cm = CheckedMmap::open(&data_path, FileKind::DocExtrasData, expected_gen, false)?;
        let offsets_cm =
            CheckedMmap::open(&off_path, FileKind::DocExtrasOffsets, expected_gen, false)?;
        if offsets_cm.typed_slice::<u64>()?.len() != num_docs + 1 {
            return Err(FormatError::CorruptPayload(
                "doc_extras_offsets length != num_docs + 1".into(),
            ));
        }
        Ok(Some(Self {
            num_docs,
            data_cm,
            offsets_cm,
        }))
    }

    pub fn get(&self, doc_id: u32) -> Result<DocExtrasRow, FormatError> {
        let idx = doc_id as usize;
        if idx >= self.num_docs {
            return Ok(DocExtrasRow::default());
        }
        let offs = self.offsets_cm.typed_slice::<u64>()?;
        let start = usize::try_from(offs[idx])
            .map_err(|_| FormatError::CorruptPayload("doc_extras offset out of bounds".into()))?;
        let end = usize::try_from(offs[idx + 1])
            .map_err(|_| FormatError::CorruptPayload("doc_extras offset out of bounds".into()))?;
        let data = self.data_cm.payload();
        if start > end || end > data.len() {
            return Err(FormatError::CorruptPayload(
                "doc_extras offset out of bounds".into(),
            ));
        }
        if start == end {
            return Ok(DocExtrasRow::default());
        }
        decode_extras(&data[start..end])
    }
}

fn read_str(buf: &[u8], pos: &mut usize) -> Result<String, FormatError> {
    let len = usize::try_from(read_varint_u32(buf, pos)?)
        .map_err(|_| FormatError::CorruptPayload("doc_extras string length overflow".into()))?;
    let end = pos
        .checked_add(len)
        .ok_or_else(|| FormatError::CorruptPayload("doc_extras string length overflow".into()))?;
    if end > buf.len() {
        return Err(FormatError::CorruptPayload(
            "doc_extras string truncated".into(),
        ));
    }
    let s = String::from_utf8(buf[*pos..end].to_vec())
        .map_err(|_| FormatError::CorruptPayload("doc_extras invalid UTF-8".into()))?;
    *pos = end;
    Ok(s)
}

fn decode_extras(buf: &[u8]) -> Result<DocExtrasRow, FormatError> {
    if buf.is_empty() {
        return Ok(DocExtrasRow::default());
    }
    let flags = buf[0];
    let mut pos = 1usize;
    let seeders_authoritative = (flags & FLAG_SEEDERS_AUTH) != 0;
    let tracker_checked_at = if (flags & FLAG_TRACKER_CHECKED) != 0 {
        let end = pos.checked_add(4).ok_or_else(|| {
            FormatError::CorruptPayload("doc_extras tracker_checked_at truncated".into())
        })?;
        if end > buf.len() {
            return Err(FormatError::CorruptPayload(
                "doc_extras tracker_checked_at truncated".into(),
            ));
        }
        let v = u32::from_le_bytes(buf[pos..end].try_into().unwrap());
        pos = end;
        v
    } else {
        0
    };
    let episodes_json = if (flags & FLAG_EPISODES_JSON) != 0 {
        Some(read_str(buf, &mut pos)?)
    } else {
        None
    };
    let release_group = if (flags & FLAG_RELEASE_GROUP) != 0 {
        Some(read_str(buf, &mut pos)?)
    } else {
        None
    };
    Ok(DocExtrasRow {
        episodes_json,
        release_group,
        seeders_authoritative,
        tracker_checked_at,
    })
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn test_doc_extras_roundtrip_and_zero_byte_empty_rows() {
        let dir = std::env::temp_dir().join(format!("dhtms_extras_test_{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();

        // Missing files -> Ok(None) for backward compatibility
        assert!(DocExtrasPlane::open_optional(&dir, Some(5), 2)
            .unwrap()
            .is_none());

        let mut w = StreamingDocExtrasWriter::new(&dir, 5, 3).unwrap();
        w.push_doc(None, None, false, 0).unwrap();
        w.push_doc(Some(r#"{"2":{"4":{}}}"#), Some("NTb"), true, 1_750_000_123)
            .unwrap();
        w.push_doc(Some("{}"), Some("  "), false, 0).unwrap();
        w.finish(3).unwrap();

        let plane = DocExtrasPlane::open_optional(&dir, Some(5), 3)
            .unwrap()
            .expect("extras plane should open");
        assert_eq!(plane.get(0).unwrap(), DocExtrasRow::default());
        assert_eq!(
            plane.get(1).unwrap(),
            DocExtrasRow {
                episodes_json: Some(r#"{"2":{"4":{}}}"#.into()),
                release_group: Some("NTb".into()),
                seeders_authoritative: true,
                tracker_checked_at: 1_750_000_123,
            }
        );
        assert_eq!(plane.get(2).unwrap(), DocExtrasRow::default());

        let _ = std::fs::remove_dir_all(&dir);
    }
}
