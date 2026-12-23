package parsers

import (
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/spencernorton/DH-Waypoint/internal/model"
)

// Console-exclusive ROM extensions (excludes raw .iso/.bin; verified in
// admission parity tests to match processors.IsGameROMExt).
var gameROMExtSet = map[string]struct{}{
	"nsp": {}, "xci": {}, "nsz": {}, "xcz": {}, "rvz": {},
	"chd": {}, "cia": {}, "3ds": {}, "nds": {}, "gba": {},
	"gbc": {}, "gb": {}, "nes": {}, "sfc": {}, "smc": {},
	"n64": {}, "z64": {}, "pbp": {}, "cso": {}, "wbfs": {},
	"gdi": {},
}

var gamePCPayloadExtSet = map[string]struct{}{
	"exe": {}, "msi": {}, "iso": {}, "bin": {}, "pak": {},
	"vpk": {}, "bsa": {}, "ba2": {}, "rpf": {}, "wad": {},
	"forge": {}, "uasset": {}, "unity3d": {}, "pck": {}, "cas": {},
	"dat": {}, "cab": {}, "arc": {}, "gog": {}, "rar": {},
	"zip": {}, "7z": {}, "sh": {}, "appimage": {}, "dmg": {},
	"pkg": {},
}

// IsConsoleROMExt reports whether ext is a console-exclusive ROM format
// (strictly excluding raw .iso and .bin).
func IsConsoleROMExt(ext string) bool {
	_, ok := gameROMExtSet[strings.ToLower(strings.TrimPrefix(strings.TrimSpace(ext), "."))]
	return ok
}

func isGamePCPayloadExt(ext string) bool {
	_, ok := gamePCPayloadExtSet[strings.ToLower(strings.TrimPrefix(strings.TrimSpace(ext), "."))]
	return ok
}

// SwitchBaseTitleID parses a 16-hex Nintendo Switch TitleID (`0100...`) and
// returns its canonical base application ID (masking off the bottom 13 bits
// `0x1FFF` so Base `..000`, Update `..800`, and DLC AOC `+0x1000|idx` all map
// to the same base application ID) along with the 13-bit suffix.
//   - suffix == 0x0000: Base application
//   - suffix == 0x0800: Update / Patch
//   - suffix >= 0x1000: DLC (Add-On Content)
func SwitchBaseTitleID(tid string) (baseID uint64, suffix uint16, ok bool) {
	s := strings.ToUpper(strings.TrimSpace(tid))
	if len(s) != 16 || !strings.HasPrefix(s, "0100") {
		return 0, 0, false
	}
	v, err := strconv.ParseUint(s, 16, 64)
	if err != nil {
		return 0, 0, false
	}
	return v & ^uint64(0x1FFF), uint16(v & 0x1FFF), true
}

// Canonical game platform codes stored per torrent in release_attributes.
const (
	GamePlatformSwitch     = "switch"
	GamePlatformWiiU       = "wiiu"
	GamePlatform3DS        = "3ds"
	GamePlatformNDS        = "nds"
	GamePlatformWii        = "wii"
	GamePlatformGameCube   = "gamecube"
	GamePlatformGBA        = "gba"
	GamePlatformGBC        = "gbc"
	GamePlatformGB         = "gb"
	GamePlatformNES        = "nes"
	GamePlatformSNES       = "snes"
	GamePlatformN64        = "n64"
	GamePlatformPS1        = "ps1"
	GamePlatformPS2        = "ps2"
	GamePlatformPS3        = "ps3"
	GamePlatformPS4        = "ps4"
	GamePlatformPS5        = "ps5"
	GamePlatformPSP        = "psp"
	GamePlatformDreamcast  = "dreamcast"
	GamePlatformXbox       = "xbox"
	GamePlatformXbox360    = "xbox360"
	GamePlatformXboxOne    = "xboxone"
	GamePlatformXboxSeries = "xboxseries"
	GamePlatformPC         = "pc"
)

var gamePlatformLabels = map[string]string{
	GamePlatformSwitch:     "Nintendo Switch",
	GamePlatformWiiU:       "Wii U",
	GamePlatform3DS:        "Nintendo 3DS",
	GamePlatformNDS:        "Nintendo DS",
	GamePlatformWii:        "Wii",
	GamePlatformGameCube:   "GameCube",
	GamePlatformGBA:        "Game Boy Advance",
	GamePlatformGBC:        "Game Boy Color",
	GamePlatformGB:         "Game Boy",
	GamePlatformNES:        "NES",
	GamePlatformSNES:       "SNES",
	GamePlatformN64:        "Nintendo 64",
	GamePlatformPS1:        "PlayStation",
	GamePlatformPS2:        "PlayStation 2",
	GamePlatformPS3:        "PlayStation 3",
	GamePlatformPS4:        "PlayStation 4",
	GamePlatformPS5:        "PlayStation 5",
	GamePlatformPSP:        "PSP",
	GamePlatformDreamcast:  "Dreamcast",
	GamePlatformXbox:       "Xbox",
	GamePlatformXbox360:    "Xbox 360",
	GamePlatformXboxOne:    "Xbox One",
	GamePlatformXboxSeries: "Xbox Series X|S",
	GamePlatformPC:         "PC",
}

// GamePlatformLabel returns the canonical display label for a platform code.
func GamePlatformLabel(code string) string {
	return gamePlatformLabels[CanonicalGamePlatform(code)]
}

// CanonicalGamePlatform normalizes aliases to canonical game platform codes.
func CanonicalGamePlatform(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = strings.NewReplacer("_", " ", "-", " ", ".", " ", "|", " ", "/", " ").Replace(s)
	s = strings.Join(strings.Fields(s), " ")
	switch s {
	case "switch", "nsw", "ns", "nintendo switch":
		return GamePlatformSwitch
	case "wiiu", "wii u", "nintendo wii u":
		return GamePlatformWiiU
	case "3ds", "n3ds", "nintendo 3ds":
		return GamePlatform3DS
	case "nds", "ds", "nintendo ds":
		return GamePlatformNDS
	case "wii", "nintendo wii":
		return GamePlatformWii
	case "gamecube", "gc", "ngc", "nintendo gamecube":
		return GamePlatformGameCube
	case "gba", "game boy advance", "gameboy advance":
		return GamePlatformGBA
	case "gbc", "game boy color", "gameboy color":
		return GamePlatformGBC
	case "gb", "game boy", "gameboy":
		return GamePlatformGB
	case "nes", "famicom", "nintendo entertainment system":
		return GamePlatformNES
	case "snes", "sfc", "super nintendo", "super famicom":
		return GamePlatformSNES
	case "n64", "nintendo 64":
		return GamePlatformN64
	case "ps1", "psx", "playstation", "playstation 1":
		return GamePlatformPS1
	case "ps2", "playstation 2":
		return GamePlatformPS2
	case "ps3", "playstation 3":
		return GamePlatformPS3
	case "ps4", "playstation 4":
		return GamePlatformPS4
	case "ps5", "playstation 5":
		return GamePlatformPS5
	case "psp", "playstation portable":
		return GamePlatformPSP
	case "dreamcast", "dc", "sega dreamcast":
		return GamePlatformDreamcast
	case "xbox", "xbox original":
		return GamePlatformXbox
	case "xbox360", "xbox 360", "x360":
		return GamePlatformXbox360
	case "xboxone", "xbox one", "xone", "xbone":
		return GamePlatformXboxOne
	case "xboxseries", "xbox series", "xbox series x", "xbox series s", "xbox series x s", "xsx":
		return GamePlatformXboxSeries
	case "pc", "windows", "win", "win32", "win64", "linux", "macos", "steam", "gog":
		return GamePlatformPC
	default:
		return ""
	}
}

// IsConsolePlatform reports whether code is a recognized console/handheld platform.
func IsConsolePlatform(code string) bool {
	c := CanonicalGamePlatform(code)
	return c != "" && c != GamePlatformPC
}

// GameInfo holds deterministically parsed console ROM or PC game release metadata.
type GameInfo struct {
	Title                   string
	Year                    model.Year
	Platform                string
	PlatformLabel           string
	Region                  string
	Revision                string
	TitleID                 string
	IGDBID                  string
	SteamAppID              string
	ReleaseGroup            string
	Format                  string
	IsConsoleROM            bool
	IsStandaloneDLCOrUpdate bool
	IsBundleOrPack          bool
}

var (
	gameIGDBIDRe   = regexp.MustCompile(`(?i)(?:^|[\s._(\[{/-])igdb[\s._:=\-]+(\d{1,8})\b`)
	gameSteamIDRe  = regexp.MustCompile(`(?i)(?:^|[\s._(\[{/-])(?:steam|appid)[\s._:=\-]+(\d{1,8})\b`)
	gameSwitchIDRe = regexp.MustCompile(`(?i)(?:^|[\s._(\[{/-])(0100[0-9a-f]{12})(?:$|[\s._)\]}\[/-])`)
	gamePSSerialRe = regexp.MustCompile(`(?i)(?:^|[\s._(\[{/-])((?:PPSA|CUSA|BLUS|BLES|BCUS|BCES|NPUB|NPEB|SLUS|SLES|SCUS|SCES|ULUS|ULES|UCUS|UCES|PCSE|PCSB)[_-]?\d{4,5})(?:$|[\s._)\]}\[/-])`)

	gameYearBracketRe = regexp.MustCompile(`[\(\[\{]\s*((?:19[789]\d|20[0-3]\d))\s*[\)\]\}]`)
	gameYearInlineRe  = regexp.MustCompile(`(?:^|[\s._-])((?:19[89]\d|20[0-3]\d))(?:$|[\s._-])`)

	gameRegionBracketRe = regexp.MustCompile(`(?i)[\(\[\{]\s*(USA|EUR|Europe|JPN|Japan|World|Global|AUS|Australia|UK|Asia|Korea|China|Germany|France|Spain|Italy|Multi\d*(?:[\s,+/-]+[A-Za-z0-9]+)*|USA\s*,\s*Europe|Europe\s*,\s*Australia|En\s*,\s*(?:Fr|De|Es|It|Ja)(?:\s*,\s*[A-Za-z]{2})*)\s*[\)\]\}]`)
	gameRevisionRe      = regexp.MustCompile(`(?i)(?:[\(\[\{]\s*(Rev\s*[A-Z0-9.]+|v\d+(?:\.\d+)*(?:\s*\+\s*[^\)\]\}]*)?|Build\s*\d+)\s*[\)\]\}]|\b(v\d+\.\d+(?:\.\d+)*|Rev\s*\d+|Build\s*\d+)\b)`)

	gameGroupBracketRe = regexp.MustCompile(`(?i)[\(\[\{]\s*(FitGirl\s*Repack|DODI\s*Repack|ElAmigos|KaOs|GOG|RUNE|CODEX|TENOKE|EMPRESS|PLAZA|FLT|SKIDROW|CPY|RAZOR1911|RELOADED|HOODLUM|DARKSiDERS|PROPHET|TINYISO|VENOM|DUPLEX|HR|Cyb1k|Opoisso893|P2P)\s*[\)\]\}]`)
	gameGroupSuffixRe  = regexp.MustCompile(`-(RUNE|CODEX|TENOKE|EMPRESS|PLAZA|FLT|SKIDROW|CPY|RAZOR1911|RELOADED|HOODLUM|DARKSiDERS|PROPHET|TINYISO|VENOM|DUPLEX|HR|GOG|ElAmigos|KaOs)$`)

	gameStandaloneUpdateRe = regexp.MustCompile(`(?i)(?:[\(\[\{]\s*(?:UPD|UPDATE|PATCH|DLC|MOD|OST|SOUNDTRACK)(?:[\s._-]+(?:v?\d+(?:\.\d+)*|pack|only|fix|hotfix))*\s*[\)\]\}]|\b(?:update\s+only|patch\s+only|dlc\s+only|dlc\s+pack|ost\s+only|original\s+soundtrack|soundtrack\s+only|mod\s+pack)\b)`)
	gameBaseIncludedRe     = regexp.MustCompile(`(?i)(?:(?:^|[\s._(\[{-])(?:base[\s._-]*\+|\+[\s._-]*(?:all[\s._-]+)?(?:dlcs?|updates?|patches?)(?:$|[\s._)\]}\[/-]))|\b(?:incl\.?\s*(?:all\s+)?(?:dlc|update)|with\s+all\s+dlc|complete\s+edition|definitive\s+edition|goty|game\s+of\s+the\s+year|deluxe\s+edition|ultimate\s+edition)\b)`)
	gamePackRe             = regexp.MustCompile(`(?i)\b(?:rom\s*set|romset|full\s*set|complete\s+(?:rom|game)s?\s+(?:set|pack|collection)|1g1r|no-?intro\s+(?:set|pack|collection)|redump\s+(?:set|pack|collection)|mega\s*pack|\d{2,}\s*(?:roms?|games?|titles?)|games?\s+pack|roms?\s+pack|everdrive\s+pack|retro\s+pack)\b`)

	gameBracketSegmentRe = regexp.MustCompile(`[\(\[\{]([^)\]\}]*)[\)\]\}]`)

	// Ordered specifically so longer / newer platforms (Wii U, Xbox Series, Xbox One, Xbox 360)
	// match before shorter prefixes (Wii, Xbox), and bare "switch" only matches inside brackets.
	gameBracketPlatformPatterns = []struct {
		platform string
		re       *regexp.Regexp
	}{
		{GamePlatformSwitch, regexp.MustCompile(`(?i)(?:^|[\s._/+,-])(?:nintendo[\s._-]*switch|nsw|switch)(?:$|[\s._/+,-])`)},
		{GamePlatformWiiU, regexp.MustCompile(`(?i)(?:^|[\s._/+,-])(?:nintendo[\s._-]*wii[\s._-]*u|wii[\s._-]*u|wiiu)(?:$|[\s._/+,-])`)},
		{GamePlatformPS5, regexp.MustCompile(`(?i)(?:^|[\s._/+,-])(?:playstation[\s._-]*5|ps5)(?:$|[\s._/+,-])`)},
		{GamePlatformPS4, regexp.MustCompile(`(?i)(?:^|[\s._/+,-])(?:playstation[\s._-]*4|ps4)(?:$|[\s._/+,-])`)},
		{GamePlatformPS3, regexp.MustCompile(`(?i)(?:^|[\s._/+,-])(?:playstation[\s._-]*3|ps3)(?:$|[\s._/+,-])`)},
		{GamePlatformPS2, regexp.MustCompile(`(?i)(?:^|[\s._/+,-])(?:playstation[\s._-]*2|ps2)(?:$|[\s._/+,-])`)},
		{GamePlatformPS1, regexp.MustCompile(`(?i)(?:^|[\s._/+,-])(?:playstation[\s._-]*1|ps1|psx|sony[\s._-]+playstation)(?:$|[\s._/+,-])`)},
		{GamePlatformPSP, regexp.MustCompile(`(?i)(?:^|[\s._/+,-])(?:playstation[\s._-]*portable|psp)(?:$|[\s._/+,-])`)},
		{GamePlatform3DS, regexp.MustCompile(`(?i)(?:^|[\s._/+,-])(?:nintendo[\s._-]*3ds|n3ds|3ds)(?:$|[\s._/+,-])`)},
		{GamePlatformNDS, regexp.MustCompile(`(?i)(?:^|[\s._/+,-])(?:nintendo[\s._-]*ds|nds)(?:$|[\s._/+,-])`)},
		{GamePlatformWii, regexp.MustCompile(`(?i)(?:^|[\s._/+,-])(?:nintendo[\s._-]*wii|wii)(?:$|[\s._/+,-])`)},
		{GamePlatformGameCube, regexp.MustCompile(`(?i)(?:^|[\s._/+,-])(?:gamecube|game[\s._-]*cube|ngc|gcn)(?:$|[\s._/+,-])`)},
		{GamePlatformGBA, regexp.MustCompile(`(?i)(?:^|[\s._/+,-])(?:game[\s._-]*boy[\s._-]*advance|gba)(?:$|[\s._/+,-])`)},
		{GamePlatformGBC, regexp.MustCompile(`(?i)(?:^|[\s._/+,-])(?:game[\s._-]*boy[\s._-]*color|gbc)(?:$|[\s._/+,-])`)},
		{GamePlatformGB, regexp.MustCompile(`(?i)(?:^|[\s._/+,-])(?:game[\s._-]*boy)(?:$|[\s._/+,-])`)},
		{GamePlatformSNES, regexp.MustCompile(`(?i)(?:^|[\s._/+,-])(?:super[\s._-]*nintendo|super[\s._-]*famicom|snes)(?:$|[\s._/+,-])`)},
		{GamePlatformNES, regexp.MustCompile(`(?i)(?:^|[\s._/+,-])(?:nintendo[\s._-]*entertainment[\s._-]*system|famicom|nes)(?:$|[\s._/+,-])`)},
		{GamePlatformN64, regexp.MustCompile(`(?i)(?:^|[\s._/+,-])(?:nintendo[\s._-]*64|n64)(?:$|[\s._/+,-])`)},
		{GamePlatformDreamcast, regexp.MustCompile(`(?i)(?:^|[\s._/+,-])(?:dreamcast|sega[\s._-]*dreamcast)(?:$|[\s._/+,-])`)},
		{GamePlatformXboxSeries, regexp.MustCompile(`(?i)(?:^|[\s._/+,-])(?:xbox[\s._-]*series(?:[\s._-]*[xs](?:[\s._/|]*[xs])?)?|xsx)(?:$|[\s._/+,-])`)},
		{GamePlatformXboxOne, regexp.MustCompile(`(?i)(?:^|[\s._/+,-])(?:xbox[\s._-]*one|xone|xbone)(?:$|[\s._/+,-])`)},
		{GamePlatformXbox360, regexp.MustCompile(`(?i)(?:^|[\s._/+,-])(?:xbox[\s._-]*360|x360)(?:$|[\s._/+,-])`)},
		{GamePlatformXbox, regexp.MustCompile(`(?i)(?:^|[\s._/+,-])(?:xbox)(?:$|[\s._/+,-])`)},
		{GamePlatformPC, regexp.MustCompile(`(?i)(?:^|[\s._/+,-])(?:pc|win64|win32|windows|gog|repack|fitgirl|dodi|elamigos)(?:$|[\s._/+,-])`)},
	}

	// Unbracketed patterns require unambiguous platform names (never bare "switch"
	// so titles like "Kill Switch" or "Switch Galaxy Ultra" are not misclassified).
	gameBarePlatformPatterns = []struct {
		platform string
		re       *regexp.Regexp
	}{
		{GamePlatformSwitch, regexp.MustCompile(`(?i)(?:^|[\s._/-])(?:nintendo[\s._-]*switch|nsw)(?:$|[\s._/-])`)},
		{GamePlatformWiiU, regexp.MustCompile(`(?i)(?:^|[\s._/-])(?:nintendo[\s._-]*wii[\s._-]*u|wii[\s._-]*u|wiiu)(?:$|[\s._/-])`)},
		{GamePlatformPS5, regexp.MustCompile(`(?i)(?:^|[\s._/-])(?:playstation[\s._-]*5|ps5)(?:$|[\s._/-])`)},
		{GamePlatformPS4, regexp.MustCompile(`(?i)(?:^|[\s._/-])(?:playstation[\s._-]*4|ps4)(?:$|[\s._/-])`)},
		{GamePlatformPS3, regexp.MustCompile(`(?i)(?:^|[\s._/-])(?:playstation[\s._-]*3|ps3)(?:$|[\s._/-])`)},
		{GamePlatformPS2, regexp.MustCompile(`(?i)(?:^|[\s._/-])(?:playstation[\s._-]*2|ps2)(?:$|[\s._/-])`)},
		{GamePlatformPSP, regexp.MustCompile(`(?i)(?:^|[\s._/-])(?:playstation[\s._-]*portable|psp)(?:$|[\s._/-])`)},
		{GamePlatformPS1, regexp.MustCompile(`(?i)(?:^|[\s._/-])(?:playstation[\s._-]*1|ps1|psx|sony[\s._-]+playstation)(?:$|[\s._/-])`)},
		{GamePlatform3DS, regexp.MustCompile(`(?i)(?:^|[\s._/-])(?:nintendo[\s._-]*3ds|n3ds|3ds)(?:$|[\s._/-])`)},
		{GamePlatformNDS, regexp.MustCompile(`(?i)(?:^|[\s._/-])(?:nintendo[\s._-]*ds|nds)(?:$|[\s._/-])`)},
		{GamePlatformWii, regexp.MustCompile(`(?i)(?:^|[\s._/-])(?:nintendo[\s._-]*wii|wii)(?:$|[\s._/-])`)},
		{GamePlatformGameCube, regexp.MustCompile(`(?i)(?:^|[\s._/-])(?:gamecube|game[\s._-]*cube|ngc|gcn)(?:$|[\s._/-])`)},
		{GamePlatformGBA, regexp.MustCompile(`(?i)(?:^|[\s._/-])(?:game[\s._-]*boy[\s._-]*advance|gba)(?:$|[\s._/-])`)},
		{GamePlatformGBC, regexp.MustCompile(`(?i)(?:^|[\s._/-])(?:game[\s._-]*boy[\s._-]*color|gbc)(?:$|[\s._/-])`)},
		{GamePlatformGB, regexp.MustCompile(`(?i)(?:^|[\s._/-])(?:game[\s._-]*boy)(?:$|[\s._/-])`)},
		{GamePlatformSNES, regexp.MustCompile(`(?i)(?:^|[\s._/-])(?:super[\s._-]*nintendo|super[\s._-]*famicom|snes)(?:$|[\s._/-])`)},
		{GamePlatformNES, regexp.MustCompile(`(?i)(?:^|[\s._/-])(?:nintendo[\s._-]*entertainment[\s._-]*system|famicom|nes)(?:$|[\s._/-])`)},
		{GamePlatformN64, regexp.MustCompile(`(?i)(?:^|[\s._/-])(?:nintendo[\s._-]*64|n64)(?:$|[\s._/-])`)},
		{GamePlatformDreamcast, regexp.MustCompile(`(?i)(?:^|[\s._/-])(?:dreamcast|sega[\s._-]*dreamcast)(?:$|[\s._/-])`)},
		{GamePlatformXboxSeries, regexp.MustCompile(`(?i)(?:^|[\s._/-])(?:xbox[\s._-]*series(?:[\s._-]*[xs](?:[\s._/|]*[xs])?)?|xsx)(?:$|[\s._/-])`)},
		{GamePlatformXboxOne, regexp.MustCompile(`(?i)(?:^|[\s._/-])(?:xbox[\s._-]*one|xone|xbone)(?:$|[\s._/-])`)},
		{GamePlatformXbox360, regexp.MustCompile(`(?i)(?:^|[\s._/-])(?:xbox[\s._-]*360|x360)(?:$|[\s._/-])`)},
		{GamePlatformXbox, regexp.MustCompile(`(?i)(?:^|[\s._/-])(?:xbox)(?:$|[\s._/-])`)},
		{GamePlatformPC, regexp.MustCompile(`(?i)(?:^|[\s._/-])(?:pc|win64|win32|windows|gog|repack|fitgirl|dodi|elamigos)(?:$|[\s._/-])`)},
	}

	gameStripBracketMetaRe = regexp.MustCompile(`(?i)[\(\[\{][^)\]\}]*(?:USA|EUR|Europe|JPN|Japan|World|Global|AUS|Asia|Multi\d*|Rev\s*[A-Z0-9.]+|v\d+(?:\.\d+)*|Build\s*\d+|NSW|Switch|Wii\s*U|PS[1-5X]|PSP|3DS|NDS|Wii|GameCube|NGC|GCN|GBA|GBC|SNES|NES|N64|Dreamcast|Xbox(?:\s*(?:Series(?:\s*[XS])?|360|One))?|PC|GOG|FitGirl|DODI|ElAmigos|KaOs|RUNE|CODEX|TENOKE|EMPRESS|VENOM|DUPLEX|NSP|XCI|NSZ|XCZ|RVZ|CHD|CIA|WBFS|GDI|PBP|CSO|BASE|UPD|DLC|igdb|steam|appid|0100[0-9a-f]{12}|(?:PPSA|CUSA|BLUS|BLES|BCUS|BCES|NPUB|NPEB|SLUS|SLES|SCUS|SCES|ULUS|ULES|UCUS|UCES)[_-]?\d{4,5}|Disc\s*\d+|En\s*,)[^)\]\}]*[\)\]\}]`)
	gameStripFormatTagRe   = regexp.MustCompile(`(?i)(?:^|[\s._-])(?:nsp|xci|nsz|xcz|rvz|chd|cia|3ds|nds|gba|gbc|gb|nes|sfc|smc|n64|z64|pbp|cso|wbfs|gdi|repack|portable|gog|multi\d+|eShop|decrypted|trimmed|patched|rf|ntsc|pal)(?:$|[\s._-])`)
	gameTrailNoiseRe       = regexp.MustCompile(`(?i)[\s._-]+(?:v\d+\.\d+(?:[.\d+a-z_-]*)?|build[\s._-]*\d+|incl\.?\s*.*|\+\s*(?:all\s+)?(?:dlcs?|updates?|bonus).*|base\s*\+\s*.*|complete\s+pack)$`)
	gameTrailingExtRe      = regexp.MustCompile(`(?i)\.(?:nsp|xci|nsz|xcz|rvz|chd|cia|3ds|nds|gba|gbc|gb|nes|sfc|smc|n64|z64|pbp|cso|wbfs|gdi|iso|bin|exe|rar|zip|7z)$`)
	gameMultiSpaceRe       = regexp.MustCompile(`\s+`)
)

// ParseGame deterministically extracts title, canonical platform, region,
// revision, console TitleID, external IDs, release group, and ROM-pack cues
// from a torrent's name and file list.
func ParseGame(name string, files []model.TorrentFile) GameInfo {
	var out GameInfo
	trimmedName := strings.TrimSpace(name)

	// 1. Inspect file extensions to find primary payload format, console ROM status,
	//    and Switch Base vs Update/DLC TitleID composition.
	var (
		primaryPath            string
		primaryExt             string
		primarySize            uint
		primarySwitchBaseTID   string
		sawSwitchTitleID       bool
		sawSwitchBaseFile      bool
		sawNonBaseSwitchFile   bool
	)
	for _, f := range files {
		ext := strings.TrimPrefix(strings.ToLower(filepath.Ext(f.Path)), ".")
		if ext == "" {
			continue
		}
		if IsConsoleROMExt(ext) {
			if m := gameSwitchIDRe.FindStringSubmatch(filepath.Base(f.Path)); len(m) == 2 {
				tid := strings.ToUpper(m[1])
				if _, suffix, ok := SwitchBaseTitleID(tid); ok {
					sawSwitchTitleID = true
					if suffix == 0 {
						sawSwitchBaseFile = true
						if primarySwitchBaseTID == "" {
							primarySwitchBaseTID = tid
						}
					} else {
						sawNonBaseSwitchFile = true
					}
				}
			}
			if !out.IsConsoleROM || f.Size > primarySize {
				out.IsConsoleROM = true
				primaryExt = ext
				primaryPath = f.Path
				primarySize = f.Size
			}
			continue
		}
		if !out.IsConsoleROM && isGamePCPayloadExt(ext) && f.Size >= primarySize {
			primaryExt = ext
			primaryPath = f.Path
			primarySize = f.Size
		}
	}
	if primaryExt == "" {
		if ext := strings.TrimPrefix(strings.ToLower(filepath.Ext(trimmedName)), "."); ext != "" {
			if IsConsoleROMExt(ext) {
				out.IsConsoleROM = true
				primaryExt = ext
			} else if isGamePCPayloadExt(ext) {
				primaryExt = ext
			}
		}
	}
	out.Format = primaryExt

	// 2. Extract explicit external IDs and console TitleIDs from name + primary file.
	//    Prefer a verified Switch Base TitleID (..000) over a larger update/DLC file.
	scanStr := trimmedName
	if primaryPath != "" {
		scanStr += " " + filepath.Base(primaryPath)
	}
	if m := gameIGDBIDRe.FindStringSubmatch(scanStr); len(m) == 2 {
		out.IGDBID = m[1]
	}
	if m := gameSteamIDRe.FindStringSubmatch(scanStr); len(m) == 2 {
		out.SteamAppID = m[1]
	}
	if primarySwitchBaseTID != "" {
		out.TitleID = primarySwitchBaseTID
	} else if m := gameSwitchIDRe.FindStringSubmatch(scanStr); len(m) == 2 {
		out.TitleID = strings.ToUpper(m[1])
		if _, suffix, ok := SwitchBaseTitleID(out.TitleID); ok && !sawSwitchTitleID {
			sawSwitchTitleID = true
			if suffix == 0 {
				sawSwitchBaseFile = true
			} else {
				sawNonBaseSwitchFile = true
			}
		}
	} else if m := gamePSSerialRe.FindStringSubmatch(scanStr); len(m) == 2 {
		out.TitleID = strings.ToUpper(strings.ReplaceAll(m[1], "_", "-"))
	}

	// 3. Determine canonical platform with strict extension precedence.
	out.Platform = inferGamePlatform(primaryExt, out.TitleID, scanStr)
	out.PlatformLabel = GamePlatformLabel(out.Platform)

	// 4. Extract region, revision, release group, pack & standalone DLC/update cues.
	if m := gameRegionBracketRe.FindStringSubmatch(scanStr); len(m) == 2 {
		out.Region = normalizeGameRegion(m[1])
	}
	if m := gameRevisionRe.FindStringSubmatch(scanStr); len(m) >= 2 {
		rev := m[1]
		if rev == "" && len(m) >= 3 {
			rev = m[2]
		}
		out.Revision = strings.TrimSpace(rev)
	}
	if m := gameGroupBracketRe.FindStringSubmatch(trimmedName); len(m) == 2 {
		out.ReleaseGroup = normalizeGameGroup(m[1])
	} else if m := gameGroupSuffixRe.FindStringSubmatch(gameTrailingExtRe.ReplaceAllString(trimmedName, "")); len(m) == 2 {
		out.ReleaseGroup = normalizeGameGroup(m[1])
	}

	out.IsBundleOrPack = gamePackRe.MatchString(trimmedName)
	if gameStandaloneUpdateRe.MatchString(trimmedName) && !gameBaseIncludedRe.MatchString(trimmedName) {
		out.IsStandaloneDLCOrUpdate = true
	}
	// If Switch ROM TitleIDs are present and NONE is a Base application (..000),
	// treat the release as a standalone Update/DLC even if the folder omits [UPD]/[DLC].
	if sawSwitchTitleID && sawNonBaseSwitchFile && !sawSwitchBaseFile {
		out.IsStandaloneDLCOrUpdate = true
	}

	// 5. Extract clean title and optional release year (preserving numeric titles).
	titleSource := trimmedName
	if primaryPath != "" && isGenericGameFolderName(trimmedName) {
		titleSource = filepath.Base(primaryPath)
	}
	out.Title, out.Year = extractGameTitleAndYear(titleSource)
	return out
}

func inferGamePlatform(ext, titleID, text string) string {
	// 1. Unambiguous console-exclusive extensions always win.
	switch ext {
	case "nsp", "xci", "nsz", "xcz":
		return GamePlatformSwitch
	case "cia", "3ds":
		return GamePlatform3DS
	case "nds":
		return GamePlatformNDS
	case "gba":
		return GamePlatformGBA
	case "gbc":
		return GamePlatformGBC
	case "gb":
		return GamePlatformGB
	case "nes":
		return GamePlatformNES
	case "sfc", "smc":
		return GamePlatformSNES
	case "n64", "z64":
		return GamePlatformN64
	case "cso":
		return GamePlatformPSP
	case "wbfs":
		return GamePlatformWii
	case "gdi":
		return GamePlatformDreamcast
	}

	// 2. Console TitleID serial prefixes strongly identify platform.
	if titleID != "" {
		switch {
		case strings.HasPrefix(titleID, "0100") && len(titleID) == 16:
			return GamePlatformSwitch
		case strings.HasPrefix(titleID, "PPSA"):
			return GamePlatformPS5
		case strings.HasPrefix(titleID, "CUSA"):
			return GamePlatformPS4
		case strings.HasPrefix(titleID, "BLUS"), strings.HasPrefix(titleID, "BLES"),
			strings.HasPrefix(titleID, "BCUS"), strings.HasPrefix(titleID, "BCES"),
			strings.HasPrefix(titleID, "NPUB"), strings.HasPrefix(titleID, "NPEB"):
			return GamePlatformPS3
		case strings.HasPrefix(titleID, "ULUS"), strings.HasPrefix(titleID, "ULES"),
			strings.HasPrefix(titleID, "UCUS"), strings.HasPrefix(titleID, "UCES"):
			return GamePlatformPSP
		case strings.HasPrefix(titleID, "SLUS"), strings.HasPrefix(titleID, "SLES"),
			strings.HasPrefix(titleID, "SCUS"), strings.HasPrefix(titleID, "SCES"):
			if hasPlatformTag(text, GamePlatformPS1) {
				return GamePlatformPS1
			}
			return GamePlatformPS2
		}
	}

	// 3. Shared console container formats (.rvz, .pbp, .chd): disambiguate via title cues,
	//    never falling back to PC for console-exclusive extensions.
	switch ext {
	case "rvz":
		if hasPlatformTag(text, GamePlatformWii) && !hasPlatformTag(text, GamePlatformWiiU) {
			return GamePlatformWii
		}
		return GamePlatformGameCube
	case "pbp":
		if hasPlatformTag(text, GamePlatformPS1) {
			return GamePlatformPS1
		}
		return GamePlatformPSP
	case "chd":
		for _, p := range []string{
			GamePlatformPS2, GamePlatformPS1, GamePlatformDreamcast,
			GamePlatformPSP, GamePlatformGameCube, GamePlatformWii,
		} {
			if hasPlatformTag(text, p) {
				return p
			}
		}
		return GamePlatformPS2
	}

	// 4. Evaluate explicit bracketed/parenthesized platform tags FIRST so
	//    title words like "Kill Switch [FitGirl Repack]" or "Switch Galaxy Ultra [PS4]"
	//    never override explicit platform brackets.
	for _, seg := range gameBracketSegmentRe.FindAllStringSubmatch(text, -1) {
		inner := strings.TrimSpace(seg[1])
		if inner == "" {
			continue
		}
		for _, pat := range gameBracketPlatformPatterns {
			if pat.re.MatchString(inner) {
				return pat.platform
			}
		}
	}

	// 5. Fallback to unambiguous unbracketed platform cues (excluding bare "switch").
	for _, pat := range gameBarePlatformPatterns {
		if pat.re.MatchString(text) {
			return pat.platform
		}
	}
	return ""
}

func hasPlatformTag(text, platform string) bool {
	for _, seg := range gameBracketSegmentRe.FindAllStringSubmatch(text, -1) {
		for _, pat := range gameBracketPlatformPatterns {
			if pat.platform == platform && pat.re.MatchString(seg[1]) {
				return true
			}
		}
	}
	for _, pat := range gameBarePlatformPatterns {
		if pat.platform == platform && pat.re.MatchString(text) {
			return true
		}
	}
	return false
}

func normalizeGameRegion(raw string) string {
	s := strings.ToUpper(strings.TrimSpace(raw))
	switch {
	case s == "USA" || strings.HasPrefix(s, "USA,"):
		return "USA"
	case s == "EUR" || s == "EUROPE" || strings.HasPrefix(s, "EUROPE,"):
		return "EUR"
	case s == "JPN" || s == "JAPAN":
		return "JPN"
	case s == "WORLD" || s == "GLOBAL":
		return "World"
	case strings.HasPrefix(s, "MULTI") || strings.HasPrefix(s, "EN,"):
		return "Multi"
	default:
		return strings.TrimSpace(raw)
	}
}

func normalizeGameGroup(raw string) string {
	s := strings.TrimSpace(raw)
	lower := strings.ToLower(s)
	switch {
	case strings.Contains(lower, "fitgirl"):
		return "FitGirl"
	case strings.Contains(lower, "dodi"):
		return "DODI"
	default:
		return s
	}
}

func isGenericGameFolderName(name string) bool {
	s := strings.ToLower(strings.TrimSpace(name))
	switch s {
	case "", "rom", "roms", "game", "games", "switch", "ps4", "ps5", "3ds", "nds", "wii", "wii u", "psp", "gba", "snes", "n64", "new folder":
		return true
	default:
		return false
	}
}

func extractGameTitleAndYear(raw string) (string, model.Year) {
	s := strings.TrimSpace(raw)
	s = gameTrailingExtRe.ReplaceAllString(s, "")
	s = strings.ReplaceAll(s, "_", " ")

	var year model.Year
	if m := gameYearBracketRe.FindStringSubmatch(s); len(m) == 2 {
		if y, err := strconv.Atoi(m[1]); err == nil && y >= 1972 && y <= 2035 {
			year = model.Year(y)
		}
		s = gameYearBracketRe.ReplaceAllString(s, " ")
	}

	// Remove trailing release group suffix like "-RUNE" / "-CODEX" before cleanup.
	s = gameGroupSuffixRe.ReplaceAllString(s, "")
	// Strip bracketed metadata (region, TitleID, platform, revision, group, IDs).
	s = strings.TrimSpace(gameStripBracketMetaRe.ReplaceAllString(s, " "))
	// Strip trailing version/repack/DLC tails.
	s = strings.TrimSpace(gameTrailNoiseRe.ReplaceAllString(s, ""))

	// Convert dot-separated scene names ("Elden.Ring.2022") to spaces.
	trimmedDots := strings.Trim(s, " .")
	if !strings.Contains(trimmedDots, " ") && strings.Count(trimmedDots, ".") >= 1 {
		s = strings.ReplaceAll(trimmedDots, ".", " ")
	} else {
		s = dotSeparatedSceneTokensToSpaces(s)
	}

	// Strip standalone format/platform cue tokens in a convergence loop so
	// adjacent tags like "Decrypted Trimmed" or "GOG Repack" both strip cleanly.
	cleaned := s
	for range 4 {
		next := gameStripFormatTagRe.ReplaceAllString(cleaned, " ")
		if next == cleaned {
			break
		}
		cleaned = next
	}
	cleaned = stripTrailingPlatformTokens(cleaned)

	// Extract inline year ONLY if title has tokens before it (preserving "2048", "1942", "Cyberpunk 2077").
	if year.IsNil() {
		if idx := gameYearInlineRe.FindStringSubmatchIndex(cleaned); idx != nil {
			prefix := strings.TrimSpace(cleaned[:idx[0]])
			if len(prefix) >= 3 {
				if y, err := strconv.Atoi(cleaned[idx[2]:idx[3]]); err == nil && y >= 1980 && y <= 2035 {
					year = model.Year(y)
					cleaned = strings.TrimSpace(prefix + " " + cleaned[idx[1]:])
				}
			}
		}
	}

	// Strip any leftover empty brackets or trailing separators.
	cleaned = strings.NewReplacer("()", " ", "[]", " ", "{}", " ").Replace(cleaned)
	cleaned = gameMultiSpaceRe.ReplaceAllString(cleaned, " ")
	cleaned = strings.Trim(cleaned, " -._:|/")

	// Fallback if aggressive stripping emptied a short numeric/literal title.
	if cleaned == "" {
		fallback := gameMultiSpaceRe.ReplaceAllString(strings.TrimSpace(raw), " ")
		fallback = gameTrailingExtRe.ReplaceAllString(fallback, "")
		fallback = strings.Trim(fallback, " -._:|/")
		return fallback, year
	}
	return cleaned, year
}

var gameTrailingPlatformRe = regexp.MustCompile(`(?i)[\s._-]+(?:nintendo\s+switch|switch|nsw|wii\s*u|playstation\s*[1-5]|ps[1-5x]|psp|nintendo\s+3ds|3ds|nintendo\s+ds|nds|wii|gamecube|gba|gbc|snes|nes|n64|dreamcast|xbox(?:\s*(?:series(?:\s*[xs])?|360|one))?|pc)$`)

func stripTrailingPlatformTokens(s string) string {
	for range 3 {
		next := gameTrailingPlatformRe.ReplaceAllString(strings.TrimSpace(s), "")
		if next == s || strings.TrimSpace(next) == "" {
			break
		}
		s = next
	}
	return s
}

func dotSeparatedSceneTokensToSpaces(s string) string {
	fields := strings.Fields(s)
	for i, f := range fields {
		trimmed := strings.Trim(f, ".")
		if !strings.Contains(trimmed, ".") {
			fields[i] = trimmed
			continue
		}
		parts := strings.Split(trimmed, ".")
		allLong := true
		for _, p := range parts {
			if len(p) < 2 {
				allLong = false
				break
			}
		}
		if allLong && len(parts) >= 2 {
			fields[i] = strings.Join(parts, " ")
		} else {
			fields[i] = trimmed
		}
	}
	return strings.Join(fields, " ")
}
