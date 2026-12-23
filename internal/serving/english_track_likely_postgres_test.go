package serving_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Synthetic cases for the inferred english_track_likely state, run through the real
// publication_audio_for_review_v1 on the real schema. Every name is made up.
type trackLikelyCase struct {
	label, name, filesStatus         string
	files                            []string
	contentType, original, original2 string // empty original = NULL
	audio                            string
	anime                            bool
	category, want                   string
	direct                           bool
}

var trackLikelyCases = []trackLikelyCase{
	{"clean film, model foreign", "Synthetic.Harbor.2026.1080p.WEB-DL.x264-GRP.mkv", "single", nil, "movie", "en", "", "foreign", false, "movie", "english_track_likely", false},
	{"clean film, model unsure", "Synthetic.Harbor.2026.1080p.WEB-DL.x264-GRP.mkv", "single", nil, "movie", "en", "", "unknown", false, "movie", "english_track_likely", false},
	{"clean TV episode", "Synthetic.Harbor.S01E02.1080p.WEB-DL.x264-GRP.mkv", "single", nil, "tv_show", "en", "", "foreign", false, "tv_show", "english_track_likely", false},
	{"model says English: unchanged", "Synthetic.Harbor.2026.1080p.WEB-DL.x264-GRP.mkv", "single", nil, "movie", "en", "", "english", false, "movie", "english_main", false},
	{"MULTi does not block", "Synthetic.Harbor.2026.MULTi.1080p.BluRay.x264-GRP.mkv", "single", nil, "movie", "en", "", "foreign", false, "movie", "english_track_likely", false},
	{"DUAL does not block", "Synthetic.Harbor.2026.DUAL.1080p.BluRay.x264-GRP.mkv", "single", nil, "movie", "en", "", "foreign", false, "movie", "english_track_likely", false},
	{"foreign subtitle tag is not audio", "Synthetic.Harbor.2026.1080p.FRENCH.SUBS.x264-GRP.mkv", "single", nil, "movie", "en", "", "foreign", false, "movie", "english_track_likely", false},
	{"SUBFRENCH is a subtitle tag", "Synthetic.Harbor.2026.1080p.SUBFRENCH.x264-GRP.mkv", "single", nil, "movie", "en", "", "foreign", false, "movie", "english_track_likely", false},
	{"subs-then-language is a subtitle tag", "Synthetic.Harbor.2026.1080p.Subs.German.x264-GRP.mkv", "single", nil, "movie", "en", "", "foreign", false, "movie", "english_track_likely", false},
	{"language word in the title only", "Synthetic.French.Harbor.2026.1080p.WEB-DL.x264-GRP.mkv", "single", nil, "movie", "en", "", "foreign", false, "movie", "english_track_likely", false},
	{"multi-file, clean", "Synthetic.Harbor.2026.1080p", "multi", []string{"Synthetic.Harbor.2026.1080p/Synthetic.Harbor.2026.1080p.mkv", "Synthetic.Harbor.2026.1080p/info.nfo"}, "movie", "en", "", "foreign", false, "movie", "english_track_likely", false},
	{"RUS tag", "Synthetic.Harbor.2026.RUS.1080p.WEB-DL.x264-GRP.mkv", "single", nil, "movie", "en", "", "foreign", false, "movie", "foreign", false},
	{"RUS+ENG tags (conservative veto)", "Synthetic.Harbor.2026.RUS.ENG.1080p.WEB-DL.x264-GRP.mkv", "single", nil, "movie", "en", "", "foreign", false, "movie", "foreign", false},
	{"FRENCH tag", "Synthetic.Harbor.2026.FRENCH.1080p.BluRay.x264-GRP.mkv", "single", nil, "movie", "en", "", "foreign", false, "movie", "foreign", false},
	{"TRUEFRENCH tag", "Synthetic.Harbor.2026.TRUEFRENCH.1080p.BluRay.x264-GRP.mkv", "single", nil, "movie", "en", "", "foreign", false, "movie", "foreign", false},
	{"VFF tag", "Synthetic.Harbor.2026.VFF.1080p.BluRay.x264-GRP.mkv", "single", nil, "movie", "en", "", "foreign", false, "movie", "foreign", false},
	{"GERMAN DL tag", "Synthetic.Harbor.2026.GERMAN.DL.1080p.BluRay.x264-GRP.mkv", "single", nil, "movie", "en", "", "foreign", false, "movie", "foreign", false},
	{"Hindi tag", "Synthetic.Harbor.2026.1080p.Hindi.WEB-DL.x264-GRP.mkv", "single", nil, "movie", "en", "", "foreign", false, "movie", "foreign", false},
	{"Russian audio tag", "Synthetic.Harbor.2026.Russian.Audio.1080p.WEB-DL.mkv", "single", nil, "movie", "en", "", "foreign", false, "movie", "foreign", false},
	{"negated English", "Synthetic.Harbor.2026.No.English.1080p.WEB-DL.mkv", "single", nil, "movie", "en", "", "foreign", false, "movie", "foreign", false},
	{"English subs tag (conservative veto)", "Synthetic.Harbor.2026.1080p.ENG.SUBS.x264-GRP.mkv", "single", nil, "movie", "en", "", "foreign", false, "movie", "foreign", false},
	{"VOSTFR tag (conservative veto)", "Synthetic.Harbor.2026.1080p.VOSTFR.x264-GRP.mkv", "single", nil, "movie", "en", "", "foreign", false, "movie", "foreign", false},
	{"foreign tag in a file name only", "Synthetic.Harbor.2026.1080p", "multi", []string{"Synthetic.Harbor.2026.1080p/Synthetic.Harbor.2026.RUS.1080p.mkv"}, "movie", "en", "", "foreign", false, "movie", "foreign", false},
	{"multi-file with no video file", "Synthetic.Harbor.2026.1080p", "multi", []string{"Synthetic.Harbor.2026.1080p/info.nfo"}, "movie", "en", "", "foreign", false, "movie", "foreign", false},
	{"single file that is not video", "Synthetic.Harbor.2026.1080p.WEB-DL.x264-GRP", "single", nil, "movie", "en", "", "foreign", false, "movie", "foreign", false},
	{"Japanese original", "Synthetic.Harbor.2026.1080p.WEB-DL.x264-GRP.mkv", "single", nil, "movie", "ja", "", "foreign", false, "movie", "foreign", false},
	{"no original language", "Synthetic.Harbor.2026.1080p.WEB-DL.x264-GRP.mkv", "single", nil, "movie", "", "", "foreign", false, "movie", "foreign", false},
	{"one English, one French work", "Synthetic.Harbor.2026.1080p.WEB-DL.x264-GRP.mkv", "single", nil, "movie", "en", "fr", "foreign", false, "movie", "foreign", false},
	{"anime", "Synthetic.Harbor.2026.1080p.WEB-DL.x264-GRP.mkv", "single", nil, "movie", "en", "", "foreign", true, "movie", "foreign", false},
	{"marker: Czech word between year and resolution", "Synthetic.Harbor.2026.Czech.1080p.WEB-DL.mkv", "single", nil, "movie", "en", "", "foreign", false, "movie", "foreign", false},
	{"marker: Hungarian word between year and resolution", "Synthetic.Harbor.2026.Hungarian.1080p.WEB-DL.mkv", "single", nil, "movie", "en", "", "foreign", false, "movie", "foreign", false},
	{"marker: Swedish word between year and resolution", "Synthetic.Harbor.2026.Swedish.1080p.WEB-DL.mkv", "single", nil, "movie", "en", "", "foreign", false, "movie", "foreign", false},
	{"marker: Dutch word between year and resolution", "Synthetic.Harbor.2026.Dutch.1080p.WEB-DL.mkv", "single", nil, "movie", "en", "", "foreign", false, "movie", "foreign", false},
	{"marker: Thai word between year and resolution", "Synthetic.Harbor.2026.Thai.1080p.WEB-DL.mkv", "single", nil, "movie", "en", "", "foreign", false, "movie", "foreign", false},
	{"marker: Latino word between year and resolution", "Synthetic.Harbor.2026.Latino.1080p.WEB-DL.mkv", "single", nil, "movie", "en", "", "foreign", false, "movie", "foreign", false},
	{"marker: Castellano word between year and resolution", "Synthetic.Harbor.2026.Castellano.1080p.WEB-DL.mkv", "single", nil, "movie", "en", "", "foreign", false, "movie", "foreign", false},
	{"marker: Kannada word between year and resolution", "Synthetic.Harbor.2026.Kannada.1080p.WEB-DL.mkv", "single", nil, "movie", "en", "", "foreign", false, "movie", "foreign", false},
	{"marker: PT-BR", "Synthetic.Harbor.2026.1080p.WEB-DL.PT-BR.mkv", "single", nil, "movie", "en", "", "foreign", false, "movie", "foreign", false},
	{"marker: VF", "Synthetic.Harbor.2026.VF.1080p.WEB-DL.mkv", "single", nil, "movie", "en", "", "foreign", false, "movie", "foreign", false},
	{"marker: Cyrillic dub word", "Synthetic Harbor 2026 Дубляж 1080p.mkv", "single", nil, "movie", "en", "", "foreign", false, "movie", "foreign", false},
	{"language word in an episode title after the year still passes", "Synthetic.Harbor.2020.S01E02.Thai.Garden.720p.WEB-DL.mkv", "single", nil, "tv_show", "en", "", "foreign", false, "tv_show", "english_track_likely", false},
	{"language word in the title before the year still passes", "Synthetic.Thai.Harbor.2026.1080p.WEB-DL.mkv", "single", nil, "movie", "en", "", "foreign", false, "movie", "english_track_likely", false},
	{"one English work plus an unmatched row", "Synthetic.Harbor.2026.1080p.WEB-DL.x264-GRP.mkv", "single", nil, "movie", "en", "-", "foreign", false, "movie", "foreign", false},
	{"model says no speech", "Synthetic.Harbor.2026.1080p.WEB-DL.x264-GRP.mkv", "single", nil, "movie", "en", "", "none", false, "movie", "unknown", false},
	{"model category is not film/TV", "Synthetic.Harbor.2026.1080p.WEB-DL.x264-GRP.mkv", "single", nil, "movie", "en", "", "foreign", false, "music", "unknown", false},
	{"marker: MVO dub tag", "Synthetic.Harbor.2026.1080p.WEB-DL.MVO.mkv", "single", nil, "movie", "en", "", "foreign", false, "movie", "foreign", false},
	{"marker: 2xMVO", "Synthetic.Harbor.2026.2xMVO.1080p.WEB-DL.mkv", "single", nil, "movie", "en", "", "foreign", false, "movie", "foreign", false},
	{"marker: LostFilm studio", "Synthetic.Harbor.S01.WEB-DLRip.LostFilm.mkv", "single", nil, "movie", "en", "", "foreign", false, "movie", "foreign", false},
	{"marker: HDRezka studio", "Synthetic.Harbor.S01E03.1080p.HDRezka.Studio.mkv", "single", nil, "movie", "en", "", "foreign", false, "movie", "foreign", false},
	{"marker: ColdFilm studio", "Synthetic.Harbor.S01E03.1080p.ColdFilm.mkv", "single", nil, "movie", "en", "", "foreign", false, "movie", "foreign", false},
	{"marker: BGAUDIO", "Synthetic.Harbor.2026.BDRip.XviD.BGAUDiO-GRP.avi", "single", nil, "movie", "en", "", "foreign", false, "movie", "foreign", false},
	{"marker: BG Audio, two words", "Synthetic Harbor 2026.J.BDRip.BG Audio.GRP.avi", "single", nil, "movie", "en", "", "foreign", false, "movie", "foreign", false},
	{"marker: Dublado", "Synthetic.Harbor.2026.1080p.WEBRip.Dublado.mkv", "single", nil, "movie", "en", "", "foreign", false, "movie", "foreign", false},
	{"marker: CZ dabing", "Synthetic.Harbor.2026.1080p.WEBRip.CZ.dabing.mkv", "single", nil, "movie", "en", "", "foreign", false, "movie", "foreign", false},
	{"marker: Lektor PL", "Synthetic.Harbor.2026.1080p.WEB-DL.Lektor.PL.mkv", "single", nil, "movie", "en", "", "foreign", false, "movie", "foreign", false},
	{"marker: PL code after the year", "Synthetic.Harbor.2026.PL.1080p.WEB-DL.x264-GRP.mkv", "single", nil, "movie", "en", "", "foreign", false, "movie", "foreign", false},
	{"marker: ITA code in an episode name", "Synthetic.Harbor.1x02.Episodio.ITA.720p.WEBRip.x264-GRP.mkv", "single", nil, "movie", "en", "", "foreign", false, "movie", "foreign", false},
	{"marker: HUN code", "Synthetic.Harbor.2026.HUN.BDRip.x264-GRP.mkv", "single", nil, "movie", "en", "", "foreign", false, "movie", "foreign", false},
	{"marker: Esp in brackets", "Synthetic Harbor (2026) [Bluray 1080p][Esp].mkv", "single", nil, "movie", "en", "", "foreign", false, "movie", "foreign", false},
	{"marker: latino word", "Synthetic Harbor (2026) BluRay 1080p latino.mkv", "single", nil, "movie", "en", "", "foreign", false, "movie", "foreign", false},
	{"marker: 5xRUS", "Synthetic.Harbor.S02.5xRUS.WEB-DLRip.XviD.avi", "single", nil, "movie", "en", "", "foreign", false, "movie", "foreign", false},
	{"marker: Spanish tracker site", "Synthetic.Harbor.1x09.HDTV.XviD.[www.DivxTotaL.com].avi", "single", nil, "movie", "en", "", "foreign", false, "movie", "foreign", false},
	{"marker: Russian tracker site", "Synthetic.Harbor.2026.WEB-DL.1080p.NNM-Club.mkv", "single", nil, "movie", "en", "", "foreign", false, "movie", "foreign", false},
	{"marker: L2 voice-over", "Synthetic.Harbor.2015.L2.WEB-DL.720p.mkv", "single", nil, "movie", "en", "", "foreign", false, "movie", "foreign", false},
	{"marker: D dub tag", "Synthetic.Harbor.2026.D.WEB-DLRip.avi", "single", nil, "movie", "en", "", "foreign", false, "movie", "foreign", false},
	{"marker: capital code before the year", "Synthetic Harbor ITA 2019 1080p.mkv", "single", nil, "movie", "en", "", "foreign", false, "movie", "foreign", false},
	{"pass: title word Italian", "Synthetic.Italian.Harbor.2003.2160p.WEB-DL.x265-GRP.mkv", "single", nil, "movie", "en", "", "foreign", false, "movie", "english_track_likely", false},
	{"pass: title word French", "Synthetic.French.Harbor.1971.REMASTERED.720p.BluRay.X264.mkv", "single", nil, "movie", "en", "", "foreign", false, "movie", "english_track_likely", false},
	{"pass: Subtitulado Esp is a subtitle tag", "Synthetic.Harbor.S01E06.720p.HDTV.Subtitulado.Esp.SC.mp4", "single", nil, "movie", "en", "", "foreign", false, "movie", "english_track_likely", false},
	{"pass: Sub ITA is a subtitle tag", "Synthetic.Harbor.2026.1080p.WEB-DL.Sub.ITA.mkv", "single", nil, "movie", "en", "", "foreign", false, "movie", "english_track_likely", false},
	{"pass: CZ SK sub is a subtitle tag", "Synthetic.Harbor.2026.1080p.WEBRip.CZ.SK.sub.mkv", "single", nil, "movie", "en", "", "foreign", false, "movie", "english_track_likely", false},
	{"pass: CZ EN lists English", "Synthetic.Harbor.2026.1080p.WEBRip.CZ.EN.mkv", "single", nil, "movie", "en", "", "foreign", false, "movie", "english_track_likely", false},
	{"pass: 2xRus 4xEng lists English", "Synthetic.Harbor.1980.1080p.BluRay.2xRus.4xEng.mkv", "single", nil, "movie", "en", "", "foreign", false, "movie", "english_track_likely", false},
	{"pass: RU is the first word of the title", "RU.2015.Synthetic.Harbor.Cup.720p.x264.mp4", "single", nil, "movie", "en", "", "foreign", false, "movie", "english_track_likely", false},
	{"pass: Thai in an episode title", "Synthetic.Harbor.S10E12.Thai.Garden.mkv", "single", nil, "movie", "en", "", "foreign", false, "movie", "english_track_likely", false},
	{"pass: Danish in an episode title", "Synthetic.Harbor.S20E05.A.Danish.Harbor.1080p.WEB-DL.mkv", "single", nil, "movie", "en", "", "foreign", false, "movie", "english_track_likely", false},
	{"pass: DUB EN lists English", "Synthetic.Harbor.2026.DUB.EN.1080p.WEB-DL.mkv", "single", nil, "movie", "en", "", "foreign", false, "movie", "english_track_likely", false},
	{"direct receipt path (no stored row)", "Synthetic.Harbor.2026.1080p.WEB-DL.x264-GRP.mkv", "single", nil, "movie", "en", "", "foreign", false, "movie", "english_track_likely", true},
}

func TestEnglishTrackLikelyAudioStates(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	pool, _ := newServingPostgresDatabase(t, ctx)
	identity := `{"artifact_digest":"synthetic"}`
	for n, tc := range trackLikelyCases {
		t.Run(tc.label, func(t *testing.T) {
			h := []byte(fmt.Sprintf("%020d", n))
			job := fmt.Sprintf("job-%d", n)
			exec := func(q string, args ...any) { t.Helper(); _, err := pool.Exec(ctx, q, args...); require.NoError(t, err) }
			files := len(tc.files)
			exec(`INSERT INTO torrents(info_hash,name,size,private,files_status,files_count,created_at,updated_at) VALUES($1,$2,100,false,$3,$4,now(),now())`, h, tc.name, tc.filesStatus, files)
			for i, f := range tc.files {
				exec(`INSERT INTO torrent_files(info_hash,"index",path,size,created_at,updated_at) VALUES($1,$2,$3,50,now(),now())`, h, i, f)
			}
			works := []string{tc.original, tc.original2}
			for i, lang := range works {
				if i == 1 && lang == "" {
					continue
				}
				if lang == "-" { // a release row with no catalogue match
					exec(`INSERT INTO torrent_contents(info_hash,content_type,languages,published_at,created_at,updated_at) VALUES($1,$2,'[]'::jsonb,now(),now(),now())`, h, tc.contentType)
					continue
				}
				id := fmt.Sprintf("w%d-%d", n, i)
				var original any
				if lang != "" {
					original = lang
				}
				exec(`INSERT INTO content(type,source,id,title,original_language,adult,created_at,updated_at) VALUES($1,'tmdb',$2,'Synthetic Harbor',$3,false,now(),now())`, tc.contentType, id, original)
				exec(`INSERT INTO torrent_contents(info_hash,content_type,content_source,content_id,languages,published_at,created_at,updated_at) VALUES($1,$2,'tmdb',$3,'[]'::jsonb,now(),now(),now())`, h, tc.contentType, id)
			}
			receipt, err := json.Marshal(map[string]any{"outcome": "completed", "job_id": job, "processor": json.RawMessage(identity),
				"trace":    map[string]any{"audio_language": tc.audio, "anime": tc.anime, "neural_heads": map[string]string{"category": tc.category}},
				"proposal": map[string]any{"language": map[string]any{"audio": audioList(tc.audio), "evidence": "metadata_claim"}}})
			require.NoError(t, err)
			conn, err := pool.Acquire(ctx)
			require.NoError(t, err)
			defer conn.Release()
			if tc.direct {
				_, err = conn.Exec(ctx, `SELECT set_config('dh_waypoint.direct_audio_receipt',$1,false)`, string(receipt))
				require.NoError(t, err)
				defer func() { _, _ = conn.Exec(ctx, `SELECT set_config('dh_waypoint.direct_audio_receipt','',false)`) }()
			} else {
				_, err = conn.Exec(ctx, `INSERT INTO processor_applications(info_hash,job_id,input_revision,applied_revision,pipeline_revision,results)
					VALUES($1,$2,'a','a','a',jsonb_build_array(jsonb_build_object('result',$3::jsonb)))`, h, job, string(receipt))
				require.NoError(t, err)
			}
			var got string
			require.NoError(t, conn.QueryRow(ctx, `SELECT publication_audio_for_review_v1($1,$2,$3::jsonb)`, h, job, identity).Scan(&got))
			require.Equal(t, tc.want, got, "%s: %s", tc.label, strings.TrimSpace(tc.name))
		})
	}
}

func audioList(audio string) []string {
	if audio == "english" {
		return []string{"en"}
	}
	return []string{"und"}
}
