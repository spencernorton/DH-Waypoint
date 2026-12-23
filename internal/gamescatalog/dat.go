package gamescatalog

import (
	"context"
	"encoding/xml"
	"errors"
	"io"
	"strings"

	"github.com/spencernorton/DH-Waypoint/internal/classifier/parsers"
	"github.com/spencernorton/DH-Waypoint/internal/model"
)

const maxDATBytes = 64 << 20 // 64 MiB safety cap per Logiqx XML DAT

// DATEntry represents a single canonical ROM record loaded from a No-Intro or
// Redump Logiqx XML DAT file.
type DATEntry struct {
	Source   string // model.SourceNoIntro or model.SourceRedump
	Platform string // canonical parsers.GamePlatform* code
	GameName string
	ROMName  string
	Size     int64
	CRC32    string // lowercase 8-hex
	MD5      string // lowercase 32-hex
	SHA1     string // lowercase 40-hex
	Serial   string
	Title    string
}

// DATCatalogIndex implements CatalogIndex over loaded No-Intro / Redump XML DATs.
//
// CRITICAL INVARIANT: Search() and LookupByTitleID() match metadata ONLY and
// MUST NEVER set DATVerified=true. DATVerified=true is returned exclusively by
// VerifyCryptographicHash() after a full payload decode computes the actual
// byte size and SHA-1 / MD5 / CRC32 digest of the ROM.
type DATCatalogIndex struct {
	byID       map[string]DATEntry // "<source>:<id>"
	bySHA1     map[string]DATEntry
	byTitleID  map[string]DATEntry // "<platform>:<serial>"
	entries    []DATEntry
}

type logiqxDatafile struct {
	Header struct {
		Name        string `xml:"name"`
		Description string `xml:"description"`
	} `xml:"header"`
	Games []struct {
		Name        string `xml:"name,attr"`
		Description string `xml:"description"`
		Serial      string `xml:"serial"`
		ROMs        []struct {
			Name   string `xml:"name,attr"`
			Size   int64  `xml:"size,attr"`
			CRC    string `xml:"crc,attr"`
			MD5    string `xml:"md5,attr"`
			SHA1   string `xml:"sha1,attr"`
			Serial string `xml:"serial,attr"`
		} `xml:"rom"`
	} `xml:"game"`
}

// ParseLogiqxDAT parses a No-Intro or Redump Logiqx XML DAT stream into a
// searchable and cryptographically verifiable DATCatalogIndex.
func ParseLogiqxDAT(r io.Reader, source, platformHint string) (*DATCatalogIndex, error) {
	if source != model.SourceNoIntro && source != model.SourceRedump {
		return nil, errors.New("gamescatalog: DAT source must be nointro or redump")
	}
	raw, err := io.ReadAll(io.LimitReader(r, maxDATBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxDATBytes {
		return nil, errors.New("gamescatalog: DAT exceeds 64 MiB bound")
	}
	var df logiqxDatafile
	if err := xml.Unmarshal(raw, &df); err != nil {
		return nil, err
	}
	plat := parsers.CanonicalGamePlatform(platformHint)
	if plat == "" {
		plat = parsers.ParseGame(df.Header.Name+" "+df.Header.Description, nil).Platform
	}
	idx := &DATCatalogIndex{
		byID:      make(map[string]DATEntry, len(df.Games)),
		bySHA1:    make(map[string]DATEntry, len(df.Games)),
		byTitleID: make(map[string]DATEntry),
		entries:   make([]DATEntry, 0, len(df.Games)),
	}
	for _, g := range df.Games {
		gName := strings.TrimSpace(g.Name)
		if gName == "" || len(g.ROMs) == 0 {
			continue
		}
		parsed := parsers.ParseGame(gName, nil)
		entryPlat := plat
		if entryPlat == "" {
			entryPlat = parsed.Platform
		}
		for _, rom := range g.ROMs {
			sha1 := strings.ToLower(strings.TrimSpace(rom.SHA1))
			crc := strings.ToLower(strings.TrimSpace(rom.CRC))
			md5 := strings.ToLower(strings.TrimSpace(rom.MD5))
			id := sha1
			if id == "" {
				id = crc
			}
			if id == "" {
				continue
			}
			romPlat := entryPlat
			if romPlat == "" {
				romPlat = parsers.ParseGame(rom.Name, nil).Platform
			}
			serial := strings.ToUpper(strings.TrimSpace(rom.Serial))
			if serial == "" {
				serial = strings.ToUpper(strings.TrimSpace(g.Serial))
			}
			if serial == "" {
				serial = parsed.TitleID
			}
			entry := DATEntry{
				Source:   source,
				Platform: romPlat,
				GameName: gName,
				ROMName:  strings.TrimSpace(rom.Name),
				Size:     rom.Size,
				CRC32:    crc,
				MD5:      md5,
				SHA1:     sha1,
				Serial:   serial,
				Title:    parsed.Title,
			}
			idx.entries = append(idx.entries, entry)
			idx.byID[source+":"+id] = entry
			if isLowerHex(sha1, 40) {
				idx.bySHA1[sha1] = entry
			}
			if serial != "" && romPlat != "" {
				idx.byTitleID[romPlat+":"+serial] = entry
			}
		}
	}
	return idx, nil
}

func (idx *DATCatalogIndex) entryToRecord(e DATEntry, verified bool) GameRecord {
	id := e.SHA1
	if id == "" {
		id = e.CRC32
	}
	var plats []string
	if e.Platform != "" {
		plats = []string{e.Platform}
	}
	var tids []string
	if e.Serial != "" {
		tids = []string{e.Serial}
	}
	rec := GameRecord{
		Source:      e.Source,
		ID:          id,
		Title:       e.Title,
		Platforms:   plats,
		TitleIDs:    tids,
		DATVerified: verified,
	}
	if verified {
		rec.DATSource = e.Source
		rec.DATSHA1 = e.SHA1
		rec.DATCRC32 = e.CRC32
	}
	return rec
}

func isLowerHex(s string, exactLen int) bool {
	if len(s) != exactLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// VerifyCryptographicHash returns a DATVerified=true GameRecord ONLY when a
// caller has performed a full payload decode and verified exact positive byte
// size and valid SHA-1 (plus optional valid CRC32/MD5 if provided) against the loaded DAT.
func (idx *DATCatalogIndex) VerifyCryptographicHash(size int64, sha1Hex, crc32Hex, md5Hex string) (GameRecord, bool) {
	if idx == nil || size <= 0 {
		return GameRecord{}, false
	}
	sha1 := strings.ToLower(strings.TrimSpace(sha1Hex))
	if !isLowerHex(sha1, 40) {
		return GameRecord{}, false
	}
	e, ok := idx.bySHA1[sha1]
	if !ok {
		return GameRecord{}, false
	}
	if e.Size <= 0 || e.Size != size {
		return GameRecord{}, false
	}
	if crc := strings.ToLower(strings.TrimSpace(crc32Hex)); crc != "" {
		if !isLowerHex(crc, 8) || (e.CRC32 != "" && crc != e.CRC32) {
			return GameRecord{}, false
		}
	}
	if md5 := strings.ToLower(strings.TrimSpace(md5Hex)); md5 != "" {
		if !isLowerHex(md5, 32) || (e.MD5 != "" && md5 != e.MD5) {
			return GameRecord{}, false
		}
	}
	return idx.entryToRecord(e, true), true
}

func (idx *DATCatalogIndex) LookupByID(_ context.Context, source, id string) (GameRecord, error) {
	if idx == nil {
		return GameRecord{}, ErrNotFound
	}
	e, ok := idx.byID[strings.ToLower(strings.TrimSpace(source))+":"+strings.ToLower(strings.TrimSpace(id))]
	if !ok {
		return GameRecord{}, ErrNotFound
	}
	// ID lookup without full payload decode NEVER asserts DATVerified.
	return idx.entryToRecord(e, false), nil
}

func (idx *DATCatalogIndex) LookupByTitleID(_ context.Context, platform, titleID string) (GameRecord, error) {
	if idx == nil {
		return GameRecord{}, ErrNotFound
	}
	plat := parsers.CanonicalGamePlatform(platform)
	tid := strings.ToUpper(strings.TrimSpace(titleID))
	if plat == "" || tid == "" {
		return GameRecord{}, ErrNotFound
	}
	e, ok := idx.byTitleID[plat+":"+tid]
	if !ok {
		return GameRecord{}, ErrNotFound
	}
	return idx.entryToRecord(e, false), nil
}

func (idx *DATCatalogIndex) Search(_ context.Context, title, platform string, _ int) ([]GameRecord, error) {
	if idx == nil {
		return nil, nil
	}
	q := strings.ToLower(strings.TrimSpace(title))
	if q == "" {
		return nil, nil
	}
	plat := parsers.CanonicalGamePlatform(platform)
	out := make([]GameRecord, 0, 8)
	for _, e := range idx.entries {
		if plat != "" && e.Platform != "" && e.Platform != plat {
			continue
		}
		if strings.Contains(strings.ToLower(e.Title), q) || strings.Contains(strings.ToLower(e.GameName), q) {
			out = append(out, idx.entryToRecord(e, false))
			if len(out) >= 10 {
				break
			}
		}
	}
	return out, nil
}
