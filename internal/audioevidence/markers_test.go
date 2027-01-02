package audioevidence

import (
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Every name in this file is invented.

const (
	eng = 1 << iota
	dual
	dub
	subs
	other
)

func marks(bits int) Marks {
	return Marks{
		English:          bits&eng != 0,
		DualAudio:        bits&dual != 0,
		Dub:              bits&dub != 0,
		EnglishSubtitles: bits&subs != 0,
		NonEnglishDub:    bits&other != 0,
	}
}

func checkNames(t *testing.T, want map[string]int) {
	t.Helper()

	for name, bits := range want {
		if got := Read(name, nil); got != marks(bits) {
			t.Errorf("Read(%q)\n got %+v\nwant %+v", name, got, marks(bits))
		}
	}
}

func TestPositiveNames(t *testing.T) {
	checkNames(t, map[string]int{
		"Quiet Harbor 2031 English Dubbed 1080p WEB x264-GRP":           eng | dub,
		"Quiet.Harbor.S01E02.ENG.DUB.1080p.WEB.x264-GRP":                eng | dub,
		"Quiet Harbor - 05 [English Dub]":                               eng | dub,
		"[Lantern] Quiet Harbor - 05 (1080p) [EngDub]":                  eng | dub,
		"[English Dubbed] Quiet Harbor - 05":                            eng | dub,
		"Quiet Harbor English Dubbed":                                   eng | dub,
		"Quiet Harbor - English Dub":                                    eng | dub,
		"Quiet Harbor 1080p Dubbed in English x264":                     eng | dub,
		"Quiet Harbor 1080p Dubbed: ENG":                                eng | dub,
		"Quiet Harbor 1080p Japanese English Dub":                       eng | dub,
		"Quiet Harbor 1080p JPN-ENG DUB":                                eng | dub,
		"Quiet Harbor 1080p English Dubbed Audio":                       eng | dub,
		"Quiet Harbor 1080p English Dub SomeGroup":                      eng | dub,
		"Quiet Harbor 1080p EN DUB x264":                                eng | dub,
		"Quiet Harbor 2031 English Audio 1080p":                         eng,
		"Quiet Harbor 1080p Audio: English, Japanese | Subs: PL":        eng,
		"Quiet Harbor 1080p Multi Audio ENG HIN":                        eng,
		"Quiet.Harbor.2031.1080p.WEB.ENG.x264-GRP":                      eng,
		"Quiet Harbor 2031 1080p English AAC x264":                      eng,
		"Quiet Harbor (2031) English 1080p":                             eng,
		"Quiet Harbor (2031) [1080p] [ENG]":                             eng,
		"Quiet.Harbor.ENG.1080p.WEB":                                    eng,
		"Quiet.Harbor.S01.ENGLISH.1080p.WEB":                            eng,
		"Quiet Harbor [ENG-JPN] 1080p":                                  eng,
		"Quiet.Harbor.1080p.x264.JPN-ENG":                               eng,
		"quiet.harbor.jpn-eng.1080p":                                    eng,
		"Quiet Harbor [JA+EN]":                                          eng,
		"Quiet Harbor 1080p Multi Audio [Hin+Tam+Tel+Eng]":              eng,
		"Quiet Harbor 1080p [Tam + Tel + Eng]":                          eng,
		"Quiet Harbor 1080p [Hindi DD5.1 + English DD5.1]":              eng,
		"Quiet Harbor 1080p ITA ENG AAC":                                eng,
		"Quiet Harbor 1080p [Dual Audio]":                               dual,
		"Quiet_Harbor_-_05_[Dual-Audio]":                                dual,
		"[Dual Audio] Quiet Harbor":                                     dual,
		"Quiet Harbor DualAudio 1080p":                                  dual,
		"Quiet Harbor 1080p Dual Audio [English + Japanese]":            eng | dual,
		"Quiet Harbor 1080p [Dual Audio] [Hindi-English]":               eng | dual,
		"Quiet Harbor 1080p Dual Audio ENG HIN x264":                    eng | dual,
		"Quiet Harbor 1080p English Dual Audio":                         eng | dual,
		"Quiet Harbor 1080p Dual Audio Hindi":                           0,
		"Quiet Harbor 2031 DUBBED 1080p":                                dub,
		"Quiet Harbor Dubbed":                                           dub,
		"Quiet Harbor (Dub)":                                            dub,
		"Quiet Harbor 1080p DUB x264-GRP":                               dub,
		"The French Orchard Dubbed 1080p":                               dub,
		"Quiet Harbor.English.Dubbed.1080p.mkv":                         eng | dub,
		"Quiet Harbor 1080p 【English Dub】":                              eng | dub,
		"Quiet Harbor 1080p \uff25\uff2e\uff27\u3000\uff24\uff35\uff22": eng | dub,
	})
}

func TestSubtitleNames(t *testing.T) {
	checkNames(t, map[string]int{
		"Quiet Harbor 1080p ENG SUBS":                    subs,
		"Quiet Harbor 1080p EngSub":                      subs,
		"Quiet Harbor 1080p x264 ESubs":                  subs,
		"Quiet Harbor 1080p English Subtitles":           subs,
		"Quiet Harbor 1080p Subs: English":               subs,
		"Quiet Harbor 1080p Subbed in English":           subs,
		"Quiet Harbor 1080p English Hardcoded Subs":      subs,
		"Quiet Harbor 1080p Dubbed ESub":                 dub | subs,
		"Quiet Harbor 1080p Dubbed English Subs":         dub | subs,
		"Quiet Harbor 1080p ENG DUB ENG SUBS":            eng | dub | subs,
		"Quiet Harbor 1080p English Dub, English Subs":   eng | dub | subs,
		"Quiet Harbor 1080p Dual Audio [ENG Subs]":       dual | subs,
		"Quiet Harbor 1080p Dual Audio ESub":             dual | subs,
		"Quiet Harbor 1080p Japanese Audio English Subs": subs,
		"Quiet Harbor 1080p Audio ENG SUB ITA":           eng,
		"Quiet Harbor 1080p English Sub/Dub":             eng | dub | subs,
		"Quiet Harbor 1080p English Dub/Sub":             eng | dub | subs,
		"Quiet Harbor 1080p Dual Subs":                   0,
		"Quiet Harbor 1080p ENG/JPN Dual Subs":           subs,
		"Quiet Harbor 1080p Dual Subtitles ENG JPN":      subs,
		"Quiet Harbor 1080p MultiSub":                    0,
		"Quiet Harbor 1080p JPN ENG SUBS":                subs,
		"Quiet Harbor 1080p Hindi Subs":                  0,
		"Quiet Harbor 1080p English Dubbed Hindi Subs":   eng | dub,
		"Quiet Harbor 1080p JPN Subs ENG Audio":          eng,
		"Quiet Harbor 1080p [Dual Audio] [ENG] [ESub]":   eng | dual | subs,
		"Quiet Harbor 1080p [ENG] [Hindi Subs]":          eng,
		"Quiet Harbor 1080p Dub & Sub":                   dub,
		// Two readings, so no claim.
		"Quiet Harbor 1080p [ENG] [Subs]":      0,
		"Quiet Harbor 1080p [Subs] [ENG]":      0,
		"Quiet Harbor 1080p [ENG] Subs":        0,
		"Quiet Harbor 1080p ENG SUB ITA":       0,
		"Quiet Harbor 1080p JPN ENG SUB ITA":   0,
		"Quiet Harbor 1080p ENG + Subs":        0,
		"Quiet Harbor 1080p Subs ENG Audio":    0,
		"Quiet Harbor 1080p English Dub Subs":  0,
		"Quiet Harbor 1080p English Dubtitles": subs,
	})
}

func TestNegativeNames(t *testing.T) {
	checkNames(t, map[string]int{
		// Titles, groups, initials and substrings.
		"":                                0,
		"English":                         0,
		"Dubbed":                          0,
		"The English Orchard 2031 1080p":  0,
		"Learning English 2031 1080p WEB": 0,
		"Learning.English.1080p.WEB":      0,
		"English Lessons 1080p":           0,
		"Quiet Harbor S01E02 The English Gardener 1080p": 0,
		"Quiet Harbor S01E02 English 1080p":              0,
		"Quiet Harbor S01E02 English Dub Rivals":         0,
		"Dan & Eng 2031 1080p":                           0,
		"Marla Eng 1080p":                                0,
		"Marla Eng 2031 1080p":                           0,
		"The King of Dub 1080p":                          0,
		"The Dual Audio Handbook":                        0,
		"A Voice Dubbed Over Time 2031":                  0,
		"Quiet Harbor 1080p x264-ENG":                    0,
		"Quiet Harbor 1080p x264-English":                0,
		"Quiet Harbor 1080p x264-English.mkv":            0,
		"Quiet Harbor 1080p x264-DUB":                    0,
		"Quiet Harbor 1080p x264-English Dub Crew":       0,
		"Quiet Harbor 1080p x264@ENG":                    0,
		"[ENG] Quiet Harbor - 05 [1080p]":                0,
		"[Eng-Fans] Quiet Harbor - 05 [1080p]":           0,
		"Quiet Harbor E.N.G. 1080p":                      0,
		"Quiet Harbor 1080p ENGINE x264":                 0,
		"Quiet Harbor 1080p DUBSTEP x264":                0,
		"Quiet Harbor 1080p Redubbed x264":               0,
		"Quiet Harbor 1080p EN x264":                     0,
		"QUIET HARBOR ENG 1080P":                         0,
		// Weak or unrelated marks.
		"Quiet Harbor 1080p MULTI x264":                    0,
		"Quiet Harbor 1080p DUAL x264":                     0,
		"Quiet Harbor 1080p Multi Audio x264":              0,
		"Quiet Harbor 1080p Japanese Audio":                0,
		"Quiet Harbor 1080p English Commentary":            0,
		"Quiet Harbor 1080p English Audio Commentary":      0,
		"Quiet Harbor 1080p English Audio Description":     0,
		"Quiet Harbor 1080p Descriptive English Audio":     0,
		"Quiet Harbor 1080p English Dub Audio Description": 0,
		"Quiet Harbor 1080p Chapters ENG":                  0,
		"Quiet Harbor 1080p English Dubbed Trailer":        0,
		"Quiet Harbor 1080p Menu English x264":             0,
		// Negations.
		"Quiet Harbor 1080p No English Dub":           0,
		"Quiet Harbor 1080p Not Dubbed":               0,
		"Quiet Harbor 1080p Isn't Dubbed":             0,
		"Quiet Harbor 1080p Undubbed":                 0,
		"Quiet Harbor 1080p Non-English":              0,
		"Quiet Harbor 1080p NonEnglish":               0,
		"Quiet Harbor 1080p Not in English":           0,
		"Quiet Harbor 1080p without English Audio":    0,
		"Quiet Harbor 1080p w/o Dual Audio":           0,
		"Quiet Harbor 1080p No English Subs or Dub":   0,
		"Quiet Harbor 1080p No Sub/Dub":               0,
		"Quiet Harbor 1080p No English Subs":          0,
		"Quiet Harbor 1080p English Dub: No":          0,
		"Quiet Harbor 1080p English Dub not included": 0,
		"Quiet Harbor 1080p English Dub is not ready": 0,
		"Quiet Harbor 1080p English Dub coming soon":  0,
		"Quiet Harbor 1080p Dual Audio missing":       0,
		"Quiet Harbor 1080p English Subs not Dubbed":  subs,
		"Quiet Harbor 1080p No Subs English Dub":      eng | dub,
		"Quiet Harbor 1080p English Dub No Subs":      eng | dub,
		"Quiet Harbor 1080p English Dub + Commentary": eng | dub,
		// Dubs and pairs without English.
		"Quiet Harbor 1080p Hindi Dubbed":                    other,
		"Quiet Harbor 1080p HindiDub":                        other,
		"Quiet Harbor 1080p Dubbed [Hindi]":                  other,
		"Quiet Harbor 1080p Dublado":                         other,
		"Quiet Harbor 1080p TRUEFRENCH":                      other,
		"Quiet Harbor 1080p Non-English Dub":                 other,
		"Quiet Harbor 1080p Hindi Sub/Dub":                   other,
		"Quiet Harbor 1080p Dual Audio [Hindi + Tamil]":      other,
		"Quiet Harbor Dual Audio 1080p [Hindi + Tamil]":      other,
		"Quiet Harbor 1080p Hindi Tamil Dual Audio":          other,
		"Quiet Harbor 1080p HIN-TAM x264":                    0,
		"Quiet Harbor 1080p Hindi x264 Dubbed":               0,
		"Quiet Harbor 1080p Hindi Dubbed x264 Dubbed":        other,
		"Learning English Hindi Dubbed 1080p":                other,
		"Quiet Harbor 1080p Hindi Dubbed English Audio":      eng | other,
		"Quiet Harbor 1080p Dual Audio Hindi Dubbed English": eng | dual | other,
		// Text that cannot be trusted.
		"Quiet Harbor 1080p \u202eEnglish Dub": 0,
		"Quiet Harbor 1080p English\x00 Dub":   0,
		"Quiet Harbor 1080p Eng\u200blish Dub": 0,
		"Quiet Harbor 1080p ENG\u200bINE x264": 0,
		"Quiet Harbor 1080p \u0415NG x264":     0, // Cyrillic first letter
		"Quiet Harbor 1080p ENGé x264":         0,
		"Quiet Harbor 1080p ENG\u0301 x264":    0,
		"Quiet Harbor 1080p ENG字幕 x264":        0,
		"Quiet Harbor 1080p ENG\xff x264":      0,
	})
}

func TestFiles(t *testing.T) {
	const name = "Quiet Harbor 1080p"

	for _, tc := range []struct {
		files []string
		want  int
	}{
		{nil, 0},
		{[]string{"Quiet.Harbor.1080p.ENG.DUB.x264-GRP.mkv"}, eng | dub},
		{[]string{"Quiet Harbor/Quiet Harbor - 05 [Dual Audio].mkv"}, dual},
		{[]string{`Quiet Harbor\Quiet Harbor - 05 [Dual Audio].mkv`}, dual},
		{[]string{"Quiet Harbor/English Dub/05.mkv", "Quiet Harbor/English Dub/06.mkv"}, eng | dub},
		{[]string{"Quiet Harbor/Dual Audio/05.mkv"}, dual},
		{[]string{"Hindi Dubbed/05.mkv", "English Dubbed/05.mkv"}, eng | dub | other},
		{[]string{"Quiet Harbor/05.mkv", "Quiet Harbor/Audio/05.eng.mka"}, eng},
		{[]string{"Quiet Harbor/Audio/English/05.mka"}, eng},
		{[]string{"Quiet Harbor/ENG Audio/05.mka"}, eng},
		{[]string{"Quiet Harbor/Audio/05.jpn.mka"}, 0},
		// Subtitle files mark subtitles only.
		{[]string{"Quiet Harbor/05.eng.srt"}, subs},
		{[]string{"Quiet Harbor/05.en.forced.srt"}, subs},
		{[]string{"Quiet Harbor/05.en-US.ass"}, subs},
		{[]string{"Subs/2_English.srt"}, subs},
		{[]string{"Subs/Quiet Harbor.English.SDH.srt"}, subs},
		{[]string{"Subs/English/05.ass"}, subs},
		{[]string{"English Subs/05.ass"}, subs},
		{[]string{"English Subs/05.spa.ass"}, 0},
		{[]string{"Quiet.Harbor.1080p.Dual.Audio.English.Dubbed.srt"}, 0},
		{[]string{"Quiet.Harbor.1080p.English.Dub.eng.srt"}, subs},
		{[]string{"Quiet Harbor.non-english.srt"}, 0},
		{[]string{"Learning English.srt", "Marla Eng.srt", "Learning.English.srt"}, 0},
		{[]string{"Quiet Harbor.eng.commentary.srt"}, 0},
		// Extras, notes, music and padding say nothing about the main audio.
		{[]string{"Quiet Harbor/Extras/English Dub.1080p.English.Dub.mkv"}, 0},
		{[]string{"English Dub/Sample/05.mkv", "Behind.The.Scenes/05 [English Dub].mkv"}, 0},
		{[]string{"Quiet Harbor 1080p English Dub sample.mkv", "sample-05 [English Dub].mkv"}, 0},
		{[]string{"English Dub.txt", "05 1080p [English Dub].nfo", "Chapters 1080p ENG.xml"}, 0},
		{[]string{"01 - English.mp3", "02 [English Dub].flac"}, 0},
		{[]string{".pad/1080p ENG DUB.mkv", "_____padding_file_0_1080p [ENG DUB].mkv", "._05 [ENG DUB].mkv"}, 0},
		{[]string{"English.mkv", "English/05.mkv", "English Dub.mkv"}, 0},
		// The place of a file on a disk is not a release mark.
		{[]string{"/srv/English Dub/05.mkv", `C:\English Dub\05.mkv`, "../English Dub/05.mkv"}, 0},
		{[]string{"/srv/English Dub/05 [Dual Audio].mkv"}, dual},
		{[]string{"", "/", ".", "..", ".mkv", "//.mkv", "a/"}, 0},
	} {
		if got := Read(name, tc.files); got != marks(tc.want) {
			t.Errorf("files %q\n got %+v\nwant %+v", tc.files, got, marks(tc.want))
		}
	}

	if got := Read("Quiet Harbor 1080p Hindi Dubbed", []string{"05 [Dubbed].mkv"}); got != marks(other) {
		t.Errorf("a generic dub file overrides the named dub language: %+v", got)
	}

	if got := Read("Quiet Harbor.eng.srt", nil); got != marks(subs) {
		t.Errorf("subtitle release: %+v", got)
	}
}

// TestTagArea checks which words make the place next to them a tag area. The
// marks are in lower case, which counts only beside such a word.
func TestTagArea(t *testing.T) {
	for _, tag := range []string{
		"2031", "1999", "S01", "Season 1", "S01E02", "1x02", "E05", "EP05", "Episode 5",
		"720p", "1080i", "4K", "10bit", "BluRay", "DDP5.1", "AAC2.0", "H264", "- 05",
	} {
		checkNames(t, map[string]int{
			"Quiet Harbor " + tag + " eng x264": eng,
			"Quiet Harbor " + tag + " dub x264": dub,
			"Quiet Harbor " + tag + " eng boat": 0,
		})
	}

	for _, word := range []string{"5131", "12345", "7p", "12k", "3abc", "2xy", "S01E", "S01Eab", "xe02", "t05", "bit", "Blue"} {
		checkNames(t, map[string]int{"Quiet Harbor " + word + " eng x264": 0})
	}

	for _, tag := range []string{"1x02", "E05", "S01E02", "Episode 5", "- 05"} {
		checkNames(t, map[string]int{
			"Quiet Harbor " + tag + " English x264": 0, // may be the episode title
			"Quiet Harbor " + tag + " ENGLISH x264": eng,
		})
	}

	checkNames(t, map[string]int{
		"2031 eng x264":                                        0, // a title that starts with a number
		"Quiet Harbor 1080p en dub x264":                       0,
		"Learning English JPN 1080p":                           0,
		"Learning ENGLISH 1080p":                               0,
		"Quiet Harbor 1080p - English x264":                    0,
		"Quiet Harbor Dubbed.zip":                              dub,
		"Quiet Harbor Dubbed.mka":                              dub,
		"Quiet Harbor 1080p ENG-JPN Subs":                      0,
		"Quiet Harbor 1080p English Forced":                    0,
		"Quiet Harbor 1080p Dubbing":                           0,
		"Quiet Harbor 1080p ENG+HIN Dubbed":                    eng | other,
		"Quiet Harbor 1080p MSubs ENG Audio":                   eng,
		"Quiet Harbor 1080p MultiSub ENG Audio":                eng,
		"[English Dub]":                                        0,
		"English Dub.mkv":                                      0,
		"QUIET HARBOR ENG JPN 1080P":                           0,
		"Quiet Harbor ENG 2031":                                eng,
		"Quiet Harbor ENG S01":                                 eng,
		"Quiet Harbor ENG S01E02":                              eng,
		"Quiet Harbor [ENG Crew] 1080p":                        0,
		"Quiet Harbor (2031 Harbor Cut) English 1080p":         0,
		"Quiet Harbor 1080p Dual Audio [Hin/Tam]":              other,
		"Quiet Harbor 1080p English Soft Forced Optional Subs": subs,
		"Quiet Harbor 1080p English Dub with Subs":             eng | dub,
		"Quiet Harbor 1080p w/Dual Audio":                      dual,
		"Quiet Harbor 1080p neither subbed nor dubbed":         0,
		"Quiet Harbor 1080p not subbed or dubbed":              0,
		"Quiet Harbor 1080p no subs and dubbed":                dub,
		"Quiet Harbor 1080p ENG, Subs":                         0,
		"Quiet Harbor 1080p ENG & Subs":                        0,
		"Quiet Harbor 1080p [Hindi Subs] [ENG]":                eng,
		"Quiet Harbor 1080p [No Subs] [ENG]":                   eng,
		"Quiet Harbor 1080p English\u00a0Dub":                  eng | dub,
	})

	for _, r := range "\x01\t\n\x1f\x7f\u0085\u009f\ufffd\u202a\u202e\u2066\u2069" {
		checkNames(t, map[string]int{"Quiet Harbor 1080p " + string(r) + " English Dub": 0})
	}
}

func TestNameAndFilesTogether(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files []string
		want  int
	}{
		// A dual-audio mark that names two other languages beats a lone ENG tag.
		{"Quiet Harbor 1080p Dual Audio [Hindi+Tamil]", []string{"05 1080p ENG x264.mkv"}, other},
		{"Quiet Harbor 1080p Dual Audio", []string{"05 1080p Hindi x264.mkv", "06 1080p Tamil x264.mkv"}, 0},
		{"Quiet Harbor 1080p Dual Audio", []string{"05 1080p Hindi x264.mkv"}, 0},
		{"Quiet Harbor 1080p Dubbed", []string{"05 1080p Hindi x264.mkv"}, 0},
		{"Quiet Harbor 1080p Dubbed", []string{"05 1080p Hindi ENG x264.mkv"}, eng | dub},
		{"Quiet Harbor", []string{"English/05.ass", "English/05.mka", "English/Audio/05.srt", "English/Subs/05.mka"}, 0},
		{"Quiet Harbor", []string{"Subs/English/05.non-english.srt"}, 0},
		{"Quiet Harbor", []string{"English Subs/Audio/05.mka"}, subs},
		{"Quiet Harbor", []string{"jpn eng.srt"}, subs},
		{"Quiet Harbor", []string{"Quiet.Harbor.2031.English.srt"}, subs},
		{"Quiet Harbor", []string{"Quiet.Harbor.S01E02.English.srt"}, subs},
		{"Quiet Harbor", []string{"Quiet.Harbor.1080p.English.srt"}, subs},
	} {
		if got := Read(tc.name, tc.files); got != marks(tc.want) {
			t.Errorf("Read(%q, %q)\n got %+v\nwant %+v", tc.name, tc.files, got, marks(tc.want))
		}
	}
}

// TestListAfterSubtitles covers languages listed behind a subtitle mark, which
// once read as English audio.
func TestListAfterSubtitles(t *testing.T) {
	const q = "Quiet Harbor 1080p "

	checkNames(t, map[string]int{
		q + "JPN SUBS ENG":               subs,
		q + "JPN SUB ITA ENG":            subs,
		q + "JPN.SUB.ENG.x264-GRP":       subs,
		q + "Japanese Subtitles English": subs,
		q + "ENG SUBS JPN ENG":           subs,
		q + "[JPN SUBS ENG]":             subs,
		q + "JPN SUBS GER":               0,
		// Neither the audio nor the subtitles are certain.
		q + "JPN SUBS, ENG":          0,
		q + "JPN SUBS 2 ENG x264":    0,
		q + "JPN SUBS [ENG]":         0,
		q + "JPN SUBS - ENG x264":    0,
		q + "HindiSub ENG":           0,
		q + "VOSTFR ENG":             0,
		q + "MultiSub ENG":           0,
		q + "JPN SUBS ENG AUDIO JPN": 0,
		// Audio with its own mark or its own place stays usable.
		q + "ENG AAC JPN SUBS":           eng,
		q + "ENG x264 SUBS JPN":          eng,
		q + "[ENG] JPN SUBS":             eng,
		q + "[ENG] [JPN SUBS]":           eng,
		q + "[JPN SUBS] [ENG]":           eng,
		q + "ENG 5.1 JPN SUBS ENG":       eng | subs,
		q + "JPN SUBS ENG DUB":           eng | dub,
		q + "JPN SUBS ENG AUDIO":         eng,
		q + "ENG AUDIO JPN SUBS ENG":     eng | subs,
		q + "English Dub JPN SUBS ENG":   eng | dub | subs,
		q + "Dual Audio ENG JPN SUB ITA": eng | dual,
	})
}

// TestExtrasAreNotTheMainAudio covers commentary, score, description and
// making-of material, whose language says nothing about the dialogue.
func TestExtrasAreNotTheMainAudio(t *testing.T) {
	const q = "Quiet Harbor 1080p "

	checkNames(t, map[string]int{
		q + "Score Only ENG x264":             0,
		q + "Isolated Score English Audio":    0,
		q + "Score ENG x264":                  0,
		q + "Music and Effects ENG x264":      0,
		q + "Music & Effects ENG x264":        0,
		q + "M&E ENG x264":                    0,
		q + "Behind The Scenes ENG x264":      0,
		q + "Behind.The.Scenes.English.Dub":   0,
		q + "[Making Of] English Dub":         0,
		q + "Featurette Dual Audio":           0,
		q + "Descriptive ENG x264":            0,
		q + "Audio Description ENG x264":      0,
		q + "ENG x264 Commentary":             0,
		q + "Commentary Track English Audio":  0,
		q + "Quiet Harbor.commentary.eng.ac3": 0,
		// Additions to the main work do not hide its own marks.
		q + "English Dub + Behind The Scenes":     eng | dub,
		q + "ENG x264 with Commentary":            eng,
		q + "Dual Audio incl Deleted Scenes":      0,
		q + "Dual Audio x264 incl Deleted Scenes": dual,
		q + "Dual Audio x264 Commentary":          dual,
		q + "English Dub x264 Commentary":         eng | dub,
	})

	for _, file := range []string{
		"05.commentary.eng.ac3", "05.eng.commentary.ac3", "commentary/05.eng.ac3", "05.commentary.eng.mka",
		"05.descriptive.eng.ac3", "05.eng.ad.ac3", "05.audio.description.eng.eac3", "05.score.eng.dts",
		"05.isolated.score.eng.mka", "05.music.eng.ac3", "05.effects.eng.ac3", "05.m&e.eng.ac3",
		"05.director.eng.ac3", "05.interview.eng.ac3", "05.eng.subs.mka", "05.eng.hi.ac3",
		"Audio/English/05.commentary.ac3", "Audio Commentary/05.eng.ac3", "Quiet Harbor Commentary/05.eng.ac3",
		"Score Only/05.eng.ac3", "Making Of/05 1080p ENG x264.mkv", "05 Behind The Scenes 1080p ENG x264.mkv",
		"Quiet Harbor Behind The Scenes/05 [English Dub].mkv", "05 Commentary 1080p ENG x264.mkv",
		"05.commentary.eng.srt",
	} {
		if got := Read("Quiet Harbor", []string{file}); got != (Marks{}) {
			t.Errorf("%q proves %+v", file, got)
		}
	}

	files := []string{"05.commentary.eng.ac3", "05.eng.ac3"}
	if got := Read("Quiet Harbor", files); got != marks(eng) {
		t.Errorf("the main track beside a commentary: %+v", got)
	}
}

// TestLanguageBeforeDub covers language names and codes that once left a
// generic dub mark behind.
func TestLanguageBeforeDub(t *testing.T) {
	const q = "Quiet Harbor 1080p "

	for _, lang := range []string{
		"Somali", "Odia", "Spa", "spa", "SPA", "Jap", "Assamese", "Uzbek", "Kurdish", "Welsh", "Som", "Tel", "Tam",
	} {
		for _, form := range []string{"@ Dubbed", "@ Dub", "@.Dubbed", "@-Dub", "[@ Dubbed]", "Dubbed @", "Dubbed [@]", "Dubbed in @"} {
			checkNames(t, map[string]int{q + strings.ReplaceAll(form, "@", lang): other})
		}
	}

	checkNames(t, map[string]int{
		"Quiet Harbor Somali Dubbed 1080p": other,
		"Quiet Harbor Odia Dubbed":         other,
		"Quiet Harbor Spa Dubbed 1080p":    0, // a language or the end of the title
		"Quiet Harbor es Dubbed 1080p":     0,
		// Words the reader does not know, where a tag would stand.
		q + "Xyzzian Dubbed":            0,
		q + "Xyzzian Dub x264":          0,
		q + "[Xyzzian Dubbed]":          0,
		q + "Dubbed Xyzzian":            0,
		q + "Dubbed in Xyzzian":         0,
		"Quiet Harbor [Xyzzian Dubbed]": 0,
		"Quiet Harbor - Xyzzian Dubbed": 0,
		"Quiet Harbor S01E02 Es Dubbed": 0,
		// Clear generic marks remain.
		"Quiet Harbor Dubbed 1080p":     dub,
		"[Lantern] Quiet Harbor Dubbed": dub,
		"[1080p] Quiet Harbor Dubbed":   dub,
		q + "Dubbed":                    dub,
		q + "Dubbed-GRP":                dub,
		q + "[Dubbed] [Lantern]":        dub,
		// An explicit English dub survives any dub beside it.
		q + "English Dub + German Dub":   eng | dub | other,
		q + "German Dub + English Dub":   eng | dub | other,
		q + "English Dub German Dub":     eng | dub | other,
		q + "[English Dub] [Somali Dub]": eng | dub | other,
		q + "English + German Dub":       eng | other,
		q + "English German Dubbed":      other,
		q + "English Dubbed Spa Dubbed":  eng | dub | other,
	})

	if got := Read("Quiet Harbor", []string{"Xyzzian Dubbed/05.mkv"}); got != (Marks{}) {
		t.Errorf("a directory with an unknown language: %+v", got)
	}

	if got := Read("Quiet Harbor", []string{"Quiet Harbor Dubbed/05.mkv"}); got != marks(dub) {
		t.Errorf("a directory with the title and a generic dub: %+v", got)
	}

	if got := Read(q+"Dual Audio", []string{"05 1080p Non-English Dub.mkv"}); got != marks(other) {
		t.Errorf("a dual-audio name with a non-English dub file: %+v", got)
	}

	if got := Read("Quiet Harbor", []string{"German Dub/05.mkv", "English Dub/05.mkv"}); got != marks(eng|dub|other) {
		t.Errorf("one directory for each dub: %+v", got)
	}
}

func TestDualAudioLanguages(t *testing.T) {
	const q = "Quiet Harbor 1080p "

	checkNames(t, map[string]int{
		q + "Dual Audio":                dual,
		q + "Dual Audio x264 [Lantern]": dual,
		q + "Dual Audio-GRP":            dual,
		// Two other languages.
		q + "Dual Audio [Jap-Spa]":       other,
		q + "Dual Audio [Jap Spa]":       other,
		q + "Dual Audio [Ja-Es]":         other,
		q + "Dual Audio Jap-Spa x264":    other,
		q + "[Dual Audio] [Jap-Spa]":     other,
		q + "Dual Audio [Somali + Odia]": other,
		// One other language leaves the second track open.
		q + "Hindi Dual Audio":        0,
		q + "Dual Audio [Hindi]":      0,
		q + "Dual Audio [Spa]":        0,
		q + "[Dual Audio] [Es]":       0,
		q + "Spa Dual Audio":          0,
		q + "Dual Audio Xyzzian":      0,
		q + "Hindi x264 Dual Audio":   0,
		q + "Dual Audio Hindi Dubbed": other,
		// English is named.
		q + "Dual Audio [Jap-Eng]":       eng | dual,
		q + "Dual Audio [Spa + English]": eng | dual,
		q + "Dual Audio [En-Es]":         eng | dual,
		q + "Dual Audio [Eng Subs]":      dual | subs,
		q + "Dual Audio [Hindi] ESub":    subs,
		// Places that only look like languages.
		q + "[Dan Eng] x264": 0,
		q + "Dan Eng x264":   0,
		q + "[EN]":           0,
	})
}

func TestFilesAreNotChangedAndOrderDoesNotMatter(t *testing.T) {
	files := []string{
		"Hindi Dubbed/05.mkv", "Quiet Harbor/05 [Dual Audio].mkv", "Subs/2_English.srt",
		"Quiet Harbor/06 1080p JPN x264.mkv", "05 [Dubbed].mkv",
	}
	before := slices.Clone(files)
	want := Read("Quiet Harbor", files)

	if !slices.Equal(files, before) {
		t.Fatalf("files changed: %q", files)
	}

	for range files {
		files = append(files[1:len(files):len(files)], files[0])
		if got := Read("Quiet Harbor", files); got != want {
			t.Errorf("order %q\n got %+v\nwant %+v", files, got, want)
		}
	}

	slices.Reverse(files)

	if got := Read("Quiet Harbor", files); got != want {
		t.Errorf("reversed: got %+v, want %+v", got, want)
	}
}

// TestMutations changes one property of a clear mark at a time: changes of
// form keep the mark, changes of meaning remove it.
func TestMutations(t *testing.T) {
	const before, after = "Quiet Harbor 2031 1080p", "x264-GRP"

	clear := map[string]int{
		"ENG": eng, "ENG JPN": eng, "ENG Dub": eng | dub, "English Dubbed": eng | dub, "English Audio": eng,
		"Dual Audio": dual, "Dubbed": dub, "Dub": dub, "ENG Subs": subs, "English Subtitles": subs,
	}

	for mark, bits := range clear {
		want := marks(bits)
		keep := []string{strings.ToUpper(mark), strings.ToLower(mark)}

		for _, s := range []string{".", "_", "-", "  ", "\u00a0", "\u3000"} {
			keep = append(keep, strings.ReplaceAll(mark, " ", s))
		}

		for _, b := range []string{"[]", "()", "{}"} {
			keep = append(keep, b[:1]+mark+b[1:], b[:1]+" "+mark+" "+b[1:])
		}

		for _, m := range keep {
			for _, s := range []string{" ", ".", "_"} {
				if got := Read(before+s+m+s+after, nil); got != want {
					t.Errorf("%q between %q: got %+v, want %+v", m, s, got, want)
				}
			}
		}

		// Any letter, digit or mark glued to a word makes it another word.
		for _, glue := range []string{"q", "Q", "7", "é", "я", "字", "\u0301"} {
			for _, m := range []string{
				glue + mark, mark + glue,
				strings.ReplaceAll(mark, " ", glue), mark[:1] + glue + mark[1:],
			} {
				if m == mark {
					continue
				}

				got := Read(before+" "+m+" "+after, nil)
				if strings.Contains(mark, " ") {
					// Half of a phrase can still be a mark, never the whole.
					if bits != dual && got == want && !halfIsMark(mark) {
						t.Errorf("%q still reads as %+v", m, got)
					}
				} else if got != (Marks{}) {
					t.Errorf("%q reads as %+v", m, got)
				}
			}
		}

		for _, neg := range []string{"No ", "Not ", "non-", "without ", "w/o ", "No.", "NEVER_"} {
			got := Read(before+" "+neg+mark+" "+after, nil)
			got.NonEnglishDub = false // "non-English Dub" states another dub

			if got != (Marks{}) {
				t.Errorf("%q reads as %+v", neg+mark, got)
			}
		}
	}
}

// halfIsMark lists phrases whose first word alone gives the same marks.
func halfIsMark(mark string) bool { return mark == "ENG JPN" || mark == "English Audio" }

func TestHugeInputIsBounded(t *testing.T) {
	clear := "Quiet Harbor 1080p English Dub x264"

	if got := Read(strings.Repeat("a", maxTextBytes)+" 1080p ENG x264", nil); got != (Marks{}) {
		t.Errorf("oversized name was read: %+v", got)
	}

	if got := Read(strings.Repeat("a", maxTextBytes), []string{clear + ".mkv"}); got != marks(eng|dub) {
		t.Errorf("an oversized name hid the files: %+v", got)
	}

	if got := Read("", []string{strings.Repeat("a/", maxTextBytes) + clear + ".mkv"}); got != (Marks{}) {
		t.Errorf("oversized path was read: %+v", got)
	}

	for _, files := range [][]string{
		{clear + ".mkv", strings.Repeat("a", maxTextBytes+1)},
		append(slices.Repeat([]string{strings.Repeat("a", maxTextBytes)}, maxTotalBytes/maxTextBytes), clear+".mkv"),
	} {
		if got := Read(clear, files); got != (Marks{}) {
			t.Errorf("a release over the limits was read: %+v", got)
		}
	}

	if got := Read(strings.Repeat("a", maxTextBytes+1), []string{clear + ".mkv"}); got != (Marks{}) {
		t.Errorf("an oversized name proves %+v", got)
	}

	filler := make([]string, maxFiles)
	for i := range filler {
		filler[i] = "Quiet Harbor/05.mkv"
	}

	filler[maxFiles-1] = clear + ".mkv"
	if got := Read("", filler); got != marks(eng|dub) {
		t.Errorf("last allowed file was not read: %+v", got)
	}

	filler[maxFiles-1] = "05.mkv"
	if got := Read("", append(filler, clear+".mkv")); got != (Marks{}) {
		t.Errorf("a file over the limit was read: %+v", got)
	}

	// Patterns that would hurt a reader with backtracking or rescans.
	start := time.Now()

	for _, part := range []string{
		"ENG ", "ENG-", "dual ", "dual audio ", "forced ", "no ", "no the ", "or ", "with ", "[", "[ENG", "ENG]",
		"- ", "sub eng ", "audio eng ", "audio 1 jpn ", "...", "ENG? ", "need the ", "only ", "ENG DUB first 1 ", "episode 1 only ENG DUB ", "ENG, ", "ENG subs ", "1080p ", "\u200b", "'", "s1e", "9", "\xff", "ENG+DUB/SUB,", "a", "(1080p)",
	} {
		text := strings.Repeat(part, maxTextBytes/len(part))
		for range 3 {
			Read(text, []string{text, text + ".mkv", text[:maxTextBytes/2] + "/a.srt"})
		}
	}

	if d := time.Since(start); d > 20*time.Second {
		t.Errorf("adversarial input took %v", d)
	}
}

func FuzzRead(f *testing.F) {
	f.Add("Quiet Harbor 1080p ENG-JPN Dual Audio [English Subs]", "Subs/2_English.srt")
	f.Add("[no] or (w/o in dubbed", `..\Dub in/05.mka`)
	f.Add("\u202e\xff -_- nonenglish", "/.mkv")
	f.Fuzz(func(t *testing.T, name, file string) {
		files := []string{file}
		got := Read(name, files)

		if files[0] != file {
			t.Fatal("files changed")
		}

		if got != Read(name, []string{file, file}) {
			t.Fatal("a repeated file changed the result")
		}
	})
}

func BenchmarkRead(b *testing.B) {
	files := make([]string, 100)
	for i := range files {
		files[i] = "Quiet Harbor 1080p/Quiet.Harbor.S01E02.1080p.WEB.DDP5.1.H.264.ENG-JPN.x264-GRP.mkv"
	}

	b.ReportAllocs()

	for b.Loop() {
		Read("Quiet Harbor 2031 1080p Dual Audio [English + Japanese]", files)
	}
}

func TestUnboundLanguageAfterSubtitleSequence(t *testing.T) {
	const f = "Night Runway 1080p JPN "
	checkNames(t, map[string]int{
		f + "SUBS [ITA] [ENG]":                            subs,
		f + "SUBS [FRA] [ITA] [ENG]":                      subs,
		f + "Sub.ITA.NUITA.ENG x264":                      0,
		f + "Legendas ENG x264":                           subs,
		f + "Subtitulos ENG x264":                         subs,
		f + "Subtítulos ENG x264":                         subs,
		f + "SUB ITA AAC ENG x264":                        0,
		f + "SUB ITA AAC ENG DUB x264":                    eng | dub,
		f + "SUB ITA AAC ENG AUDIO x264":                  eng,
		f + "SUBS [ITA] [ENG DUB]":                        eng | dub,
		"Night Runway Luganda Dubbed 1080p":               other,
		"Night Runway 1080p Dual Audio [Luganda+Spanish]": other,
		"Night Runway 1080p Dual Audio":                   dual,
		"Night Runway 1080p English Dub + German Dub":     eng | dub | other,
	})
}

// TestRefusedEnglish covers names that rule English audio out next to a
// generic or contradictory mark.
func TestRefusedEnglish(t *testing.T) {
	const q = "Quiet Harbor 1080p "

	for _, mark := range []string{"Dual Audio", "Dubbed", "English Dub", "English Audio", "ENG x264"} {
		for _, no := range []string{
			"(No English)", "[Not English]", "(No English Audio)", "| Not in English", "(without English Audio)",
			"(English Audio Removed)", "(English Dub: None)", "(English Dub N/A)",
		} {
			checkNames(t, map[string]int{q + mark + " " + no: 0, q + no + " " + mark: 0})
		}
	}

	checkNames(t, map[string]int{
		// A refusal of something else leaves the audio mark alone.
		q + "Dual Audio No English Subs":          dual,
		q + "Dual Audio No English or Hindi Subs": dual,
		q + "Dual Audio Non-English Signs":        dual,
		q + "Dual Audio, No English Commentary":   dual,
		q + "English Dub No Hindi Dub":            eng | dub,
		q + "English Dub missing episode 5":       0,
		q + "English Audio, Non-English Dub":      eng | other,
		"No English 2031 Dual Audio 1080p":        dual,
		q + "Japanese Audio removed, English Dub": eng | dub,
		q + "Watermark removed English Dub":       eng | dub,
		q + "English Dub Only":                    eng | dub,
		q + "[English Audio Only]":                eng,
		q + "[English Only]":                      0, // audio or subtitles
		q + "Japanese Audio Only Dual Audio":      0,
		q + "Japanese Only Dubbed":                0,
		q + "ENG Subs Only Dubbed":                subs,
		q + "Dual Audio English Subs Only":        dual | subs,
		q + "Dual Audio JPN KOR ENG Subs":         subs,
		q + "Dual Audio JPN ENG Subs":             subs,
		q + "Dual Audio (JPN Commentary)":         0,
		q + "[Dual Audio] [Commentary]":           0,
		// A doubt about another language does not turn a generic mark into proof.
		q + "JPN | [Missing] Dual Audio":    0,
		q + "FRA | [Sub/Dub]":               0,
		q + "[Hindi Dubbed] (Bonus) Dubbed": other,
		q + "[English Dub] [Chapters]":      eng | dub,
	})

	for _, tc := range []struct {
		files []string
		want  int
	}{
		{[]string{"No English Dub/05 [Dual Audio].mkv"}, 0},
		{[]string{"Quiet Harbor/No English/05.eng.mka"}, 0},
		{[]string{"No English 2031/05 [Dual Audio].mkv"}, dual},
		{[]string{"Japanese Audio Only/05 [Dual Audio].mkv"}, 0},
		{[]string{"05 [English Dub].mkv", "06 [No English Audio].mkv"}, 0},
	} {
		if got := Read("Quiet Harbor", tc.files); got != marks(tc.want) {
			t.Errorf("files %q\n got %+v\nwant %+v", tc.files, got, marks(tc.want))
		}
	}
}

// TestUncertainPhrases covers marks that are wanted, doubted, partial or cut.
func TestUncertainPhrases(t *testing.T) {
	const q = "Quiet Harbor 1080p "

	for _, mark := range []string{"English Dub", "English Audio", "Dual Audio"} {
		for _, form := range []string{
			"Need @", "Waiting for @", "Missing @", "Removed @", "Fake @", "Partial @", "Can't find @",
			"@ TBA", "@: TBD", "@ N/A", "@ Incomplete", "@ (Partial)", "@ - FAKE", "@?", "(@?)",
			"@...", "@…", "[@...]", "[@", "(@", "Bonus @", "@ Bonus", "Bonus: @", "@ [Bonus]", "Extras @",
		} {
			checkNames(t, map[string]int{q + strings.ReplaceAll(form, "@", mark): 0})
		}
	}

	checkNames(t, map[string]int{
		q + "[ENG":                              0,
		q + "ENG...":                            0,
		q + "Bonus Audio ENG":                   0,
		q + "English Audio DVS":                 0,
		q + "English Audio AD":                  0,
		q + "Dubbed from ENG x264":              0,
		q + "English Dub + Extras":              eng | dub,
		q + "English Dub x264 + Bonus Features": eng | dub,
		// The same words in a title, and dots or question marks elsewhere.
		"Missing 2031 English Dub 1080p":         eng | dub,
		"Missing English Dub 1080p":              eng | dub,
		"The Fake English Dubbed 1080p":          eng | dub,
		"Bonus 2031 English Dub 1080p":           eng | dub,
		"Extras S01 1080p ENG x264":              eng,
		"Quiet Harbor... 1080p English Dub x264": eng | dub,
		"Who Is Quiet? 1080p English Dub":        eng | dub,
	})
}

// TestBareTagBesideForeignLabel: "Hindi Dubbed [ENG]" may mean subtitles or the
// original, so the bare tag is no proof. Lists, multi-track and labelled marks are.
func TestBareTagBesideForeignLabel(t *testing.T) {
	const q = "Quiet Harbor 1080p "

	checkNames(t, map[string]int{
		q + "Hindi Dubbed [ENG]":                             other,
		q + "Hindi Dubbed ENG x264":                          other,
		q + "Japanese Audio [ENG]":                           0,
		q + "JPN Audio ENG x264":                             0,
		"Quiet Harbor ENG 1080p Hindi Dubbed":                other,
		q + "[Subs: FRA] [ENG]":                              0,
		q + "ENG (PGS)":                                      0,
		q + "Hindi Dubbed + ENG x264":                        eng | other,
		q + "Hindi Dubbed [ENG-HIN]":                         eng | other,
		q + "Hindi Dubbed English Audio":                     eng | other,
		q + "MULTI Hindi Dubbed ENG x264":                    eng | other,
		q + "MULTI TRUEFRENCH ENGLISH x264":                  eng | other,
		q + "VFF ENG x264":                                   eng | other,
		q + "Audio: Japanese AAC English AC3":                eng,
		q + "Audio 1: Japanese, Audio 2: English":            eng,
		q + "Audio 1 JPN Audio 2 KOR Audio 3 ENG":            eng,
		q + "Audio 1: Japanese, Audio 2: English Commentary": 0,
		q + "English Audio 5.1 x264":                         eng,
	})

	for _, tc := range []struct {
		name  string
		files []string
		want  int
	}{
		{"Quiet Harbor", []string{"Hindi Dubbed/05 1080p ENG x264.mkv"}, other},
		{"Quiet Harbor Dual Audio", []string{"05 1080p Hindi Audio ENG x264.mkv"}, eng | dual},
		{"Quiet Harbor", []string{"Hindi/05.mkv", "English/05 1080p ENG x264.mkv"}, eng},
		{"Quiet Harbor", []string{"Hindi Dubbed/05.mkv", "Audio/05.eng.mka"}, eng | other},
	} {
		if got := Read(tc.name, tc.files); got != marks(tc.want) {
			t.Errorf("Read(%q, %q)\n got %+v\nwant %+v", tc.name, tc.files, got, marks(tc.want))
		}
	}
}

// TestNestedDirectories covers directories whose parts disagree or hold extras.
func TestNestedDirectories(t *testing.T) {
	for file, want := range map[string]int{
		"Quiet Harbor/English Dubbed/Hindi Dubbed/05.mkv": other,
		"English Dub/Japanese Audio/05.mkv":               0,
		"English Dub/05 [Hindi Dub].mkv":                  other,
		"Hindi Dubbed/English Dubbed/05.mkv":              eng | dub | other,
		"English Dub/Season 1/05.mkv":                     eng | dub,
		"Quiet Harbor/Specials/05 [English Dub].mkv":      eng | dub,
		// The innermost language directory names the track.
		"Audio/English/Japanese/05.mka": 0,
		"Audio/Japanese/English/05.mka": eng,
		"Subs/English/Japanese/05.ass":  0,
		"Subs/en/05.srt":                subs,
		"en/05.srt":                     0,
		// Extras, also below or behind a title.
		"Quiet Harbor Extras/05 [English Dub].mkv":          0,
		"Quiet Harbor/Disc 2 Extras/05 [English Dub].mkv":   0,
		"Quiet Harbor/Bonus Material/05 [English Dub].mkv":  0,
		"Quiet Harbor/Bonus Audio/05.eng.ac3":               0,
		"Quiet Harbor/05.bonus.eng.ac3":                     0,
		"Quiet Harbor/Promo/05 [English Dub].mkv":           0,
		"English Dub/Quiet Harbor.sample/05.mkv":            0,
		"Quiet Harbor S01 + Extras/05 [English Dub].mkv":    eng | dub,
		"Quiet Harbor S01 with Extras/05 [English Dub].mkv": eng | dub,
		"Extras S01/05 [English Dub].mkv":                   eng | dub,
	} {
		if got := Read("Quiet Harbor", []string{file}); got != marks(want) {
			t.Errorf("%q\n got %+v\nwant %+v", file, got, marks(want))
		}
	}

	if got := Read("Quiet Harbor Dubbed 1080p", []string{"Audio/Hindi/05.mka"}); got != (Marks{}) {
		t.Errorf("a generic dub with a Hindi track directory: %+v", got)
	}
}

// TestWeakeningProperties combines every clear mark with text that may only
// weaken it, in both orders and split over name and file.
func TestWeakeningProperties(t *testing.T) {
	clear := []string{
		"ENG x264", "English Dub", "English Audio", "Dual Audio", "Dual Audio [ENG-JPN]", "Dubbed", "JPN-ENG",
		"ENG Subs", "Hindi Dubbed", "MULTI ENG x264",
	}
	proves := func(m Marks) bool { return m.English || !m.NonEnglishDub && (m.DualAudio || m.Dub) }

	for _, mark := range clear {
		base := Read("Quiet Harbor 1080p "+mark, nil)

		for _, weak := range []string{
			"[No English Audio]", "[Japanese Audio]", "[Hindi Dubbed]", "[Japanese Audio Only]", "[JPN Subs]",
			"[English Subs]", "[English Commentary]", "[Need English Dub]", "[English Dub?]", "[Bonus Audio ENG]",
			"[English Dub Episode 1 only]", "[Japanese Only]", "[ENG Hindi Dubbed]", "[Subbed]", "(Episodes 1-3)",
			"[Xyzzian]", "[English Subs...",
		} {
			for _, got := range []Marks{
				Read("Quiet Harbor 1080p "+mark+" "+weak, nil),
				Read("Quiet Harbor 1080p "+weak+" "+mark, nil),
				Read("Quiet Harbor 1080p "+mark, []string{"05 1080p " + weak + ".mkv"}),
				Read("Quiet Harbor 1080p "+weak, []string{"05 1080p " + mark + ".mkv"}),
			} {
				if proves(got) && !proves(base) {
					t.Errorf("%q with %q became proof: %+v", mark, weak, got)
				}

				refuses := weak == "[No English Audio]" || weak == "[English Dub Episode 1 only]" || weak == "[Japanese Only]"
				if refuses && proves(got) {
					t.Errorf("%q with %q still proves English: %+v", mark, weak, got)
				}
			}
		}
	}
}

// TestLimitedMarks covers marks that the text confines to a part of the
// release. They prove nothing and withdraw other claims as well.
func TestLimitedMarks(t *testing.T) {
	const q = "Quiet Harbor 1080p "

	for _, mark := range []string{"English Dub", "English Dubbed", "English Audio", "Dual Audio", "Dubbed", "[ENG Dub]"} {
		for _, form := range []string{
			"@ Episode 1 only", "@ (Episode 1 only)", "@ [Ep. 1-3 Only]", "@ - Episode 1 only", "@, Episode 1 only",
			"@ S01E01 only", "@ Season 1 Only", "@ only for Episode 1", "@ only episode 1", "@, only episodes 1-3",
			"@ for Episodes 1-3", "@ in Episode 1", "@ up to Episode 5", "@ until S01E05", "@ except Episode 5",
			"@ (first 3 episodes)", "@ (some episodes)", "@ first 10 minutes", "@ Disc 1 Only", "@ (Movie Only)",
			"Episode 1 only @", "(Episode 1 only) @", "First 3 Episodes @", "Some Episodes @", "Only Episode 1 @",
			"@ of Episode 1", "@ x264 Episode 1 only", "@ DDP5.1 (Episode 1 only)", "@ [x264] [Episode 1 only]",
			"Only Episode 1 has @", "Episode 1 only in @",
		} {
			name := q + strings.ReplaceAll(form, "@", mark)
			checkNames(t, map[string]int{name: 0})

			if got := Read(name, []string{"Quiet Harbor/05 [English Dub].mkv"}); got != (Marks{}) {
				t.Errorf("%q with a dubbed file reads as %+v", name, got)
			}
		}
	}

	checkNames(t, map[string]int{
		q + "English Dub (Episodes 1-3)":    0, // a part or the whole pack
		q + "Mostly English Dubbed":         0,
		q + "English Dub Episodes 1-3":      0,
		q + "English Dub (Ep 1-3)":          0,
		q + "ENG Episode 1 only":            0,
		q + "English Dub (Episode 1)":       eng | dub, // the episode of this release
		q + "[English Dub] [Episodes 1-12]": eng | dub,
		q + "ENG Subs Episode 1 only":       0,
		// Ranges and words that confine nothing.
		"Quiet Harbor Episodes 1-12 English Dubbed 1080p":   eng | dub,
		"Quiet Harbor English Dubbed (Episodes 1-12) 1080p": eng | dub,
		"Quiet Harbor English Dubbed Episodes 1-12 1080p":   eng | dub,
		"Quiet Harbor S01E01-E12 English Dub 1080p":         eng | dub,
		"Quiet Harbor S01E01 English Dub Only 1080p":        eng | dub,
		"Quiet Harbor English Dub Only S01E01 1080p":        eng | dub,
		"Quiet Harbor S01E01 Only English Dub 1080p":        eng | dub,
		"[English Dub] Quiet Harbor Episode 1 1080p":        eng | dub,
		"[English Dub] The Only Harbor 1080p":               eng | dub,
		"[English Dub] Last Harbor Season 1 1080p":          eng | dub,
		"The First Episode Dubbed 1080p":                    dub,
		"The Last Season English Dub 1080p":                 eng | dub,
		"Quiet Harbor Dubbed in 1080p":                      dub,
		q + "English Dub Season 1 Complete":                 eng | dub,
		q + "English Dub (Season 1)":                        eng | dub,
		q + "English Dub of the Movie":                      eng | dub,
		q + "English Dub x264 Episode 1":                    eng | dub,
		q + "English Dub, Japanese Audio for Episodes 2-12": 0,
		q + "Ep 1 English Dub, Ep 2-12 Japanese Audio":      0,
		q + "English Dub + Episode 0 only":                  eng | dub,
	})
}

// TestExclusiveLanguage covers text that leaves no room for English dialogue.
func TestExclusiveLanguage(t *testing.T) {
	const q = "Quiet Harbor 1080p "

	for _, mark := range []string{"English Dub", "English Audio", "ENG x264", "Dual Audio", "Dubbed", "ENG-JPN", "MULTI ENG x264"} {
		for _, sole := range []string{
			"Japanese Audio Only", "Japanese Only", "Japanese Audio Exclusively", "Only Japanese Audio", "JPN Audio Only", "Original Audio Only",
			"Subbed Only", "Sub Only",
		} {
			checkNames(t, map[string]int{
				q + mark + ", " + sole:       0,
				q + mark + " [" + sole + "]": 0,
				q + "[" + sole + "] " + mark: 0,
			})

			for _, got := range []Marks{
				Read(q+mark, []string{"05 1080p [" + sole + "].mkv"}),
				Read(q+"["+sole+"]", []string{"05 1080p " + mark + ".mkv", "Audio/05.eng.mka"}),
			} {
				if got != (Marks{}) {
					t.Errorf("%q and %q in name and file: %+v", mark, sole, got)
				}
			}
		}
	}

	checkNames(t, map[string]int{
		q + "English Dub, Japanese Audio Only":        0,
		q + "Japanese Audio Only English Dub":         0,
		q + "English Dub, Hindi Dub Only":             0,
		q + "English Dub (Not Dubbed)":                0,
		q + "Not Dubbed English Audio":                eng,
		q + "English Dub, Japanese Audio":             eng | dub,
		q + "English Dub, Japanese Subs Only":         eng | dub,
		q + "English Dub, Japanese Commentary Only":   0,
		q + "English Dub [Forced Subs Only]":          eng | dub,
		"The Only Japanese Orchard English Dub 1080p": eng | dub,
	})
}

// TestAmbiguousPairs covers English words that may belong to the subtitles or
// stand beside another dub.
func TestAmbiguousPairs(t *testing.T) {
	const q = "Quiet Harbor 1080p "

	checkNames(t, map[string]int{
		q + "ENG Hindi Dubbed":              other,
		q + "ENG HIN Dub x264":              other,
		q + "English Hindi Dubbed [ENG]":    other,
		q + "Dual Audio ENG Hindi Dubbed":   eng | dual | other,
		q + "MULTI ENG Hindi Dubbed":        eng | other,
		q + "ENG+HIN Dubbed":                eng | other,
		q + "ENG-HIN Dubbed":                eng | other,
		q + "Hindi English Dubbed":          eng | dub,
		q + "Hindi Dubbed English, English": other,
		q + "ENG, ENG Subs":                 eng | subs,
		// A dual-audio mark followed by subtitles.
		q + "Dual Audio JPN + ENG Subs":     subs,
		q + "Dual Audio JPN ENG Subs x264":  subs,
		q + "Dual Audio JPN and ENG Subs":   subs,
		q + "Dual Audio JPN-ENG Subs":       dual | subs,
		q + "Dual Audio | JPN ENG Subs":     dual | subs,
		q + "Dual Audio ENG Subs":           dual | subs,
		q + "Dual Audio [JPN ENG] ENG Subs": eng | dual | subs,
		// A bare tag and subtitles of no stated language.
		q + "ENG x264 Subs":             0,
		q + "ENG AAC Subs":              0,
		q + "[ENG] x264 [Subs]":         0,
		q + "Subbed ENG x264":           subs,
		q + "English Subbed x264 [ENG]": subs,
		q + "ENG x264 No Subs":          eng,
		q + "ENG x264 MultiSub":         eng,
		q + "ENG x264 ESub":             eng | subs,
		q + "ENG x264 Hindi Subs":       eng,
		q + "ENG-JPN x264 Subs":         eng,
		q + "English Audio x264 Subs":   eng,
		q + "English Dub x264 Subs":     eng | dub,
		q + "Zero English Audio":        0,
		"Ground Zero 1080p English Dub": eng | dub,
		q + "Ground Zero English Dub":   eng | dub,
		// Each language with its codec names its own track.
		q + "Japanese Audio DDP5.1 English DDP5.1": eng,
		q + "Japanese Audio AAC English AAC x264":  eng,
		q + "Japanese Audio AAC English x264":      0,
		q + "Japanese Audio AAC [ENG]":             0,
	})

	for _, file := range []string{"Subbed/05 1080p ENG x264.mkv", "English Subbed/05 1080p ENG x264.mkv"} {
		if got := Read("Quiet Harbor", []string{file}); got.English || got.DualAudio || got.Dub {
			t.Errorf("%q reads as %+v", file, got)
		}
	}
}

// TestForeignListsBeatGenericMarks: a stated list of other languages outweighs
// "Dual Audio", "Dubbed" and a lone ENG tag, also with a note behind a language.
func TestForeignListsBeatGenericMarks(t *testing.T) {
	const q = "Quiet Harbor 1080p "

	checkNames(t, map[string]int{
		q + "Hindi ORG Dual Audio":                    0,
		"Quiet Harbor Hindi ORG Dual Audio 1080p":     0,
		q + "Hindi (ORG) Dual Audio":                  0,
		q + "Dubbed [Hindi ORG]":                      0,
		q + "Dubbed [Hindi Xyz]":                      0,
		q + "Hindi HQ Dubbed":                         0,
		q + "Dual Audio x264 Hindi Xyz":               0,
		q + "Dual Audio [Hindi + Tamil] [ENG]":        other,
		q + "Dual Audio [Hindi] [Tamil] [ENG]":        other,
		q + "Hindi-Tamil Dual Audio ENG x264":         other,
		q + "Multi Audio [Hindi + Tamil] [ENG]":       0,
		q + "[Hindi + Tamil] ENG x264":                0,
		q + "[Hindi] [ENG]":                           0,
		q + "[Hindi ORG] [ENG]":                       0,
		q + "Japanese Audio ENG x264 Multi Subs":      0,
		q + "Japanese Audio ENG x264 Multi-Subs":      0,
		q + "Japanese Audio ENG x264 Multiple Subs":   0,
		q + "Japanese Audio ENG x264 Multi Lang Subs": 0,
		q + "Multi Subs Japanese Audio ENG x264":      0,
		// English inside the list, or with its own label, still counts.
		q + "Dual Audio [English + Hindi ORG]":         eng | dual,
		q + "Dual Audio [Hindi ORG + English]":         eng | dual,
		q + "Dual Audio [Hindi ORG 5.1 + English 5.1]": eng | dual,
		q + "Dual Audio [JPN] [ENG]":                   eng | dual,
		q + "Multi Audio [Hin] [Tam] [Eng]":            eng,
		q + "MULTI ENG x264 Multi Subs":                eng,
		q + "Multi Subs English Dub":                   eng | dub,
		q + "English Dub [Hindi + Tamil Subs]":         eng | dub,
		q + "Dual Audio x264-French Lantern":           dual,
		"The French Orchard Dual Audio 1080p":          dual,
		"The Japanese Version Dubbed 1080p":            dub,
		"Xyzzian Harbor Dubbed 1080p":                  dub,
	})

	for _, tc := range []struct {
		name string
		file string
		want int
	}{
		{"Dubbed", "Hindi/05.mkv", 0},
		{"Dubbed", "Quiet Harbor/Hindi/05.mkv", 0},
		{"Dubbed", "Quiet Harbor/hi/05.mkv", 0},
		{"Dubbed", "Hindi ORG/05.mkv", 0},
		{"Dubbed", "Hindi Version 1080p/05.mkv", 0},
		{"Dubbed", "Hindi 05.mkv", 0},
		{"Dubbed", "05.hin.mka", 0},
		{"Dual Audio", "Hindi/05.mkv", 0},
		{"ENG x264", "Hindi/05.mkv", 0},
		{"Dubbed", "Quiet Harbor/05.mkv", dub},
		{"Dual Audio", "It/05.mkv", dual}, // a word, not a code
	} {
		if got := Read(q+tc.name, []string{tc.file}); got != marks(tc.want) {
			t.Errorf("%q with %q\n got %+v\nwant %+v", tc.name, tc.file, got, marks(tc.want))
		}
	}

	// A directory that repeats the title names no language.
	if got := Read("Latin 2031 1080p Dual Audio", []string{"Latin/05.mkv"}); got != marks(dual) {
		t.Errorf("a title that is a language: %+v", got)
	}
}

// TestRefusedTracks covers refusals that name the track in other words, or that
// stand in a place the reader once skipped.
func TestRefusedTracks(t *testing.T) {
	const q = "Quiet Harbor 1080p "

	for _, no := range []string{
		"No English Track", "No English Tracks", "No English Dialogue", "No English Voices", "Without English Language Track",
		"No English Language Audio", "No English Soundtrack", "English Track Missing", "English track not included",
		"No audio in English", "No English/Hindi Track", "No Hindi or English Audio", "Japanese Track Only", "English: No",
	} {
		for _, mark := range []string{"Dual Audio", "Dubbed", "English Dub"} {
			checkNames(t, map[string]int{q + mark + " (" + no + ")": 0, q + "[" + no + "] " + mark: 0})
		}
	}

	checkNames(t, map[string]int{
		"Quiet Harbor Dual Audio No English Track 1080p": 0,
		q + "Dual Audio (No English Subtitle Track)":     dual,
		q + "Dual Audio (No Hindi Track)":                dual,
		q + "Dual Audio (English Track)":                 dual,
		q + "No Dubs, English Audio":                     eng,
	})

	for _, tc := range []struct {
		name  string
		files []string
		want  int
	}{
		// ".Sub" and ".AC3" end a release name here, not a file name.
		{"Quiet.Harbor.1080p.No.English.Audio.Eng.Sub", []string{"05 [English Dub].mkv"}, subs},
		{"Quiet.Harbor.1080p.Japanese.Audio.Only.Eng.Sub", []string{"05 [Dual Audio].mkv"}, subs},
		{"Quiet.Harbor.1080p.Hindi.Dubbed.Eng.Sub", []string{"05 [Dubbed].mkv"}, other | subs},
		{"Quiet.Harbor.1080p.Japanese.Audio.Eng.Sub", []string{"05 [ENG].mkv"}, subs},
		{"Quiet.Harbor.1080p.English.Dub.Episode.1.Only.Eng.Sub", []string{"05 [English Dub].mkv"}, 0},
		{"Quiet.Harbor.1080p.No.English.Dub.Eng.Subs.AC3", []string{"05 [English Dub].mkv"}, subs},
		{"Quiet.Harbor.1080p.Dual.Audio.Eng.Sub", []string{"05.mkv"}, dual | subs},
		{"Quiet.Harbor.1080p.English.Dub.Eng.Sub", []string{"05.mkv"}, eng | dub | subs},
		{"Quiet.Harbor.1080p.English.Dub.Eng.Sub", nil, subs}, // perhaps a subtitle file
		{"Quiet.Harbor.1080p.No.English.Audio.Eng.Sub", []string{"05 [English Dub].mka"}, subs},
		// Notes and subtitles may refuse audio, and a disk location too.
		{q + "Dual Audio", []string{"05.mkv", "No English Audio.txt"}, 0},
		{q + "Dual Audio", []string{"05.mkv", "05 [Japanese Audio Only].srt"}, 0},
		{q + "Dual Audio", []string{"/srv/No English Audio/05.mkv"}, 0},
		{q + "Dual Audio", []string{"05.mkv", "Subs/05.non-english.srt"}, dual},
	} {
		if got := Read(tc.name, tc.files); got != marks(tc.want) {
			t.Errorf("Read(%q, %q)\n got %+v\nwant %+v", tc.name, tc.files, got, marks(tc.want))
		}
	}
}

// TestTrailersAndSamples covers extras that are named first or inside a name.
func TestTrailersAndSamples(t *testing.T) {
	for _, file := range []string{
		"Trailer (English).mkv", "Sample [ENG].mkv", "Trailer.ENG.mkv", "Trailer.eng.ac3", "Sample.eng.srt",
		"Teaser 1 [English Dub].mkv", "Trailer 1080p English Dub.mkv", "[Trailer] Quiet Harbor [ENG].mkv",
		"Trailer Quiet Harbor (English).mkv", "Quiet Harbor Trailer (English).mkv", "Quiet.Harbor.Trailer.1080p.ENG.x264.mkv",
		"Bonus [ENG].mkv", "Interview (English).mkv", "Deleted Scene 1 [English Dub].mkv", "Trailer (English)/05.mkv",
	} {
		if got := Read("Quiet Harbor 1080p", []string{file}); got != (Marks{}) {
			t.Errorf("%q proves %+v", file, got)
		}
	}

	for _, file := range []string{"Trailer (English).mkv", "Sample [ENG].mkv", "Sample 1080p English Dub.mkv"} {
		if got := Read(file, []string{file}); got != (Marks{}) {
			t.Errorf("a release of the single file %q proves %+v", file, got)
		}
	}

	checkNames(t, map[string]int{
		"Trailer (English)":                          0,
		"Sample [ENG].mkv":                           0,
		"Quiet Harbor Trailer 1080p English Dub":     0,
		"Quiet Harbor 1080p English Dub + Trailer":   eng | dub,
		"The Trailer 1080p English Dub":              eng | dub,
		"Trailer Park Harbor 2031 1080p English Dub": eng | dub,
		"Sample 2031 1080p Dual Audio":               dual,
	})

	for _, tc := range []struct {
		name  string
		files []string
		want  int
	}{
		{"Trailer Park Harbor 1080p", []string{"Trailer Park Harbor 1080p English Dub.mkv"}, eng | dub},
		{"Quiet Harbor 1080p", []string{"05 [English Dub + Commentary].mkv"}, eng | dub},
		// An extra says nothing against the main work either.
		{"Quiet Harbor 1080p Dubbed", []string{"Quiet Harbor.mkv", "Trailer (Hindi).mkv"}, dub},
		{"Quiet Harbor 1080p English Dub", []string{"Quiet Harbor.mkv", "Sample (Japanese Audio).mkv"}, eng | dub},
	} {
		if got := Read(tc.name, tc.files); got != marks(tc.want) {
			t.Errorf("Read(%q, %q)\n got %+v\nwant %+v", tc.name, tc.files, got, marks(tc.want))
		}
	}
}

// TestUnreadableInput: a name or path that cannot be read may hide a refusal,
// so the release has no mark, wherever the clear mark stands.
func TestUnreadableInput(t *testing.T) {
	const clear = "Quiet Harbor 1080p English Dub"

	for _, bad := range []string{
		"[No English Audio]\a", "\x00", "a\tb", "a\u0085b", "\xff", "\ufffd", "N\u200bo English Audio", "\u202eoiduA",
		strings.Repeat("a", maxTextBytes+1),
	} {
		for _, got := range []Marks{
			Read(clear+" "+bad, nil),
			Read(clear+" "+bad, []string{"05 [English Dub].mkv"}),
			Read(clear, []string{"05 [English Dub].mkv", bad + ".mkv"}),
			Read(clear, []string{bad + "/05.mkv"}),
			Read(clear, []string{bad + ".jpg", "05.mkv"}),
		} {
			if got != (Marks{}) {
				t.Errorf("%.40q proves %+v", bad, got)
			}
		}
	}

	if got := Read(clear, []string{"05.mkv", "../06.mkv"}); got != (Marks{}) {
		t.Errorf("a path that leaves the release proves %+v", got)
	}

	if got := Read(clear, []string{"Café... 港 👩\u200d🚀/05.mkv"}); got != marks(eng|dub) {
		t.Errorf("an ordinary path in other scripts: %+v", got)
	}
}

// TestFilesThatDisagree: one part in another language leaves the release without
// a mark, while versions and tracks of the same part belong together.
func TestFilesThatDisagree(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files []string
		want  int
	}{
		{"", []string{"p01 English Dub.mkv", "p02 Japanese Audio.mkv"}, 0},
		{"", []string{"p01 English Dub.mkv", "p02 Japanese.mkv"}, 0},
		{"", []string{"p01 English Dub.mkv", "p02 [JPN].mkv"}, 0},
		{"", []string{"p01 Dual Audio.mkv", "p02 Japanese Audio.mkv"}, 0},
		{"", []string{"p01 English Dub.mkv", "p02 Hindi Dub.mkv"}, other},
		{"", []string{"p01 English Dub.mkv", "p02 Hindi Dub [ENG].mkv"}, other},
		{"", []string{"p01 English Dub.mkv", "p02 Dual Audio [Hindi + Tamil].mkv"}, other},
		{"", []string{"p01 English Dub.mkv", "p02 Subbed.mkv"}, 0},
		{"", []string{"CD1 English Dub/a.mkv", "CD2 Japanese/a.mkv"}, 0},
		{"", []string{"S01 English Dub/05.mkv", "S02 Japanese Audio/05.mkv"}, 0},
		{"English Dub", []string{"p01.mkv", "p02 Japanese Audio.mkv"}, 0},
		{"English Dub", []string{"Hindi/05.mkv"}, 0},
		// The same part twice, a separate track, or nothing that disagrees.
		{"", []string{"p01 English Dub.mkv", "p02 English Dub.mkv"}, eng | dub},
		{"", []string{"p01 English Dub.mkv", "p01 Japanese Audio.mkv"}, eng | dub},
		{"", []string{"English Dub/05.mkv", "Japanese Audio/05.mkv"}, eng | dub},
		{"", []string{"05.1080p.HIN.DDP5.1.H.264.mkv", "05.1080p.ENGLISH.DUB.AAC2.0.H.264.mkv"}, eng | dub},
		{"", []string{"05 [Japanese Audio].mkv", "Audio/05.eng.mka"}, eng},
		{"", []string{"Quiet Harbor [Japanese Audio].mkv", "Audio/track.eng.ac3"}, eng},
		{"English Dub", []string{"05.mkv", "05.jpn.mka"}, eng | dub},
		{"English Dub", []string{"Quiet Harbor S01E02 French 1080p.mkv", "Quiet Harbor S01E03 The Greek Voice 1080p.mkv"}, eng | dub},
	} {
		for range 2 {
			if got := Read("Quiet Harbor 1080p "+tc.name, tc.files); got != marks(tc.want) {
				t.Errorf("%q with %q\n got %+v\nwant %+v", tc.name, tc.files, got, marks(tc.want))
			}

			slices.Reverse(tc.files)
		}
	}
}

// TestManyPathsAreBounded fills the whole budget with names that are costly to
// read, each in its own directory.
func TestManyPathsAreBounded(t *testing.T) {
	for _, tc := range []struct {
		part string
		size int
	}{{"a/", 200}, {"a/", 4000}, {"audio eng ", 4000}, {"audio 1 jpn ", 4000}, {"[ENG", 200}} {
		files := make([]string, min(maxFiles, maxTotalBytes/(tc.size+20)))
		for i := range files {
			files[i] = strconv.Itoa(i) + "/" + strings.Repeat(tc.part, tc.size/len(tc.part)) + ".mkv"
		}

		if !readable("", files) {
			t.Fatalf("%q is over the limits", tc.part)
		}

		start := time.Now()

		Read("", files)

		if d := time.Since(start); d > 10*time.Second { // well under a second without the race detector
			t.Errorf("%d paths of %q took %v", len(files), tc.part, d)
		}
	}
}
