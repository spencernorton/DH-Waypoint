package admission

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/spencernorton/DH-Waypoint/internal/classifier/classification"
	"github.com/spencernorton/DH-Waypoint/internal/database/dao"
	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/spencernorton/DH-Waypoint/internal/protocol"
	v1 "github.com/spencernorton/DH-Waypoint/processorapi/v1"
	"github.com/stretchr/testify/require"
)

func TestRematchRejectsUnclearInput(t *testing.T) {
	hash := strings.Repeat("a", 40)
	for name, line := range map[string]string{
		"misspelled field":    `{"info_hash":"` + hash + `","content_type":"tv_show","unlnik":true}`,
		"two values":          `{"info_hash":"` + hash + `"} {"info_hash":"` + hash + `"}`,
		"trailing bracket":    `{"info_hash":"` + hash + `"}]`,
		"trailing brace":      `{"info_hash":"` + hash + `"}}`,
		"trailing number":     `{"info_hash":"` + hash + `"} 42`,
		"not JSON":            `{info_hash}`,
		"short hash":          `{"info_hash":"abc"}`,
		"match and unlink":    `{"info_hash":"` + hash + `","content_type":"movie","unlink":true,"match":{"content_type":"movie","source":"tmdb","id":"1"}}`,
		"unlink without type": `{"info_hash":"` + hash + `","unlink":true}`,
		"two types":           `{"info_hash":"` + hash + `","content_type":"movie","match":{"content_type":"tv_show","source":"tmdb","id":"1"}}`,
	} {
		out := (&Rematcher{}).ProcessLine(context.Background(), []byte(line), true)
		require.Equal(t, RematchResultError, out.Result, name)
		require.False(t, out.Applied, name)
		require.NotEmpty(t, out.Detail, name)
	}
}

func TestBuildRematchedTorrentContentPrecedenceAndRules(t *testing.T) {
	t.Parallel()
	h, err := protocol.ParseInfoHash(strings.Repeat("c", 40))
	require.NoError(t, err)
	en := model.ParseLanguage("en").Language
	fr := model.ParseLanguage("fr").Language
	es := model.ParseLanguage("es").Language
	ja := model.ParseLanguage("ja").Language

	tor := model.Torrent{
		InfoHash:   h,
		Name:       "Harbor.Watch.2021.S01E05.720p.HDTV.x264-PARSE.mkv",
		Size:       500,
		FilesCount: model.NewNullUint(1),
	}

	tOld := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	tNew := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	pubBase := time.Date(2024, 2, 2, 0, 0, 0, 0, time.UTC)
	pubOther := time.Date(2024, 3, 3, 0, 0, 0, 0, time.UTC)
	createdBase := time.Date(2023, 6, 1, 0, 0, 0, 0, time.UTC)
	createdOther := time.Date(2023, 7, 1, 0, 0, 0, 0, time.UTC)

	// Base row matches target ID (tv_show:tmdb:2002) even though other row is newer.
	baseTC := model.TorrentContent{
		ID:                 h.String() + ":tv_show:tmdb:2002",
		InfoHash:           h,
		ContentType:        model.NewNullContentType(model.ContentTypeTvShow),
		ContentSource:      model.NewNullString("tmdb"),
		ContentID:          model.NewNullString("2002"),
		VideoResolution:    model.NewNullVideoResolution(model.VideoResolutionV1080p),
		VideoSource:        model.NewNullVideoSource(model.VideoSourceWEBDL),
		ReleaseGroup:       model.NewNullString("BASEGRP"),
		EnglishAudio:       model.NullEnglishAudio{Valid: true, EnglishAudio: model.EnglishAudioDub},
		EnglishAudioSource: model.NewNullString(model.EnglishAudioSourceName),
		PublishedAt:        pubBase,
		CreatedAt:          createdBase,
		UpdatedAt:          tOld,
		Size:               2000,
		Seeders:            model.NewNullUint(12),
		Languages:          model.Languages{fr: {}, es: {}},
		Episodes:           model.Episodes{1: {9: {}}},
		ReleaseGranularity: model.NewNullReleaseGranularity(model.ReleaseGranularityEpisode),
		ReleaseDate:        model.NewDateFromParts(2021, 8, 9),
	}
	otherTC := model.TorrentContent{
		ID:                   h.String() + ":movie:tmdb:1001",
		InfoHash:             h,
		ContentType:          model.NewNullContentType(model.ContentTypeMovie),
		ContentSource:        model.NewNullString("tmdb"),
		ContentID:            model.NewNullString("1001"),
		VideoResolution:      model.NewNullVideoResolution(model.VideoResolutionV2160p),
		VideoCodec:           model.NewNullVideoCodec(model.VideoCodecX265),
		Video3D:              model.NewNullVideo3D(model.Video3DV3D),
		VideoModifier:        model.NewNullVideoModifier(model.VideoModifierREMUX),
		ReleaseAttributes:    &model.ReleaseAttributes{Version: 1, Parser: model.ReleaseAttributesParser, HDRFormats: []string{"HDR10"}},
		PublishedAt:          pubOther,
		CreatedAt:            createdOther,
		UpdatedAt:            tNew,
		Size:                 9000,
		FilesCount:           model.NewNullUint(7),
		Seeders:              model.NewNullUint(99),
		Leechers:             model.NewNullUint(4),
		AnimeAbsoluteEpisode: model.NewNullUint(42),
		Languages:            model.Languages{ja: {}},
		ReleaseDate:          model.NewDateFromParts(2020, 11, 30),
	}
	existing := []storedContentRow{
		{TC: otherTC, ContentOriginalLanguage: model.ParseLanguage("ja")},
		{TC: baseTC, ContentOriginalLanguage: model.ParseLanguage("fr")},
	}

	newWork := model.Content{
		Type:             model.ContentTypeTvShow,
		Source:           "tmdb",
		ID:               "2002",
		Title:            "Harbor Watch",
		ReleaseYear:      2021,
		OriginalLanguage: model.ParseLanguage("en"),
	}
	attrs := classification.ContentAttributes{
		ContentType:     model.NewNullContentType(model.ContentTypeTvShow),
		VideoResolution: model.NewNullVideoResolution(model.VideoResolutionV720p),
		VideoSource:     model.NewNullVideoSource(model.VideoSourceTV),
		VideoCodec:      model.NewNullVideoCodec(model.VideoCodecX264),
		ReleaseGroup:    model.NewNullString("PARSE"),
		Languages:       model.Languages{ja: {}}, // parsed name has ja, not fr
		Episodes:        model.Episodes{1: {5: {}}},
	}
	procRes := v1.Result{
		Proposal: &v1.Proposal{
			Language: &v1.LanguageClaim{EnglishAudio: "sub"},
		},
		Trace: json.RawMessage(`{"anime":true}`),
	}

	got := buildRematchedTorrentContent(tor, model.ContentTypeTvShow, &newWork, attrs, procRes, true, existing)
	// Base row wins over other stored row and fresh parse.
	require.Equal(t, model.VideoResolutionV1080p, got.VideoResolution.VideoResolution)
	require.Equal(t, model.VideoSourceWEBDL, got.VideoSource.VideoSource)
	require.Equal(t, "BASEGRP", got.ReleaseGroup.String)
	require.Equal(t, model.EnglishAudioDub, got.EnglishAudio.EnglishAudio)
	require.Equal(t, model.EnglishAudioSourceName, got.EnglishAudioSource.String)
	require.Equal(t, pubBase, got.PublishedAt)
	require.Equal(t, createdBase, got.CreatedAt)
	require.Equal(t, uint(2000), got.Size)
	require.Equal(t, uint(12), got.Seeders.Uint)
	// Other stored row fills fields missing from base row before falling back to parse.
	require.Equal(t, model.VideoCodecX265, got.VideoCodec.VideoCodec)
	require.Equal(t, model.Video3DV3D, got.Video3D.Video3D)
	require.Equal(t, model.VideoModifierREMUX, got.VideoModifier.VideoModifier)
	require.NotNil(t, got.ReleaseAttributes)
	require.Equal(t, []string{"HDR10"}, got.ReleaseAttributes.HDRFormats)
	require.Equal(t, uint(7), got.FilesCount.Uint)
	require.Equal(t, uint(4), got.Leechers.Uint)
	// TV target keeps stored episodes, anime_absolute_episode, release_granularity, and same-type release_date.
	require.Equal(t, model.Episodes{1: {9: {}}}, got.Episodes)
	require.Equal(t, uint(42), got.AnimeAbsoluteEpisode.Uint)
	require.Equal(t, model.ReleaseGranularityEpisode, got.ReleaseGranularity.ReleaseGranularity)
	require.Equal(t, model.NewDateFromParts(2021, 8, 9), got.ReleaseDate)
	// Languages: stored {fr,es,ja} + parsed {ja} + new {en} - old {fr} (ja kept because parsed has it).
	require.Contains(t, got.Languages, en)
	require.Contains(t, got.Languages, es)
	require.Contains(t, got.Languages, ja)
	require.NotContains(t, got.Languages, fr)
	// is_anime recomputed because hasModelAnswer + en origLang -> false (not fansub).
	require.False(t, got.IsAnime)
	require.Equal(t, h.String()+":tv_show:tmdb:2002", got.ID)
	require.Contains(t, got.Tsv.String(), "basegrp")

	// Movie target clears episodes, anime_absolute_episode, release_granularity,
	// and the stored date, which earlier versions made up from the year alone.
	movieWork := model.Content{
		Type:        model.ContentTypeMovie,
		Source:      "tmdb",
		ID:          "9001",
		Title:       "Harbor Watch",
		ReleaseYear: 2021,
	}
	gotMovie := buildRematchedTorrentContent(tor, model.ContentTypeMovie, &movieWork, attrs, v1.Result{}, false, existing)
	require.Empty(t, gotMovie.Episodes)
	require.False(t, gotMovie.AnimeAbsoluteEpisode.Valid)
	require.False(t, gotMovie.ReleaseGranularity.Valid)
	require.True(t, gotMovie.ReleaseDate.IsNil())
	// When no target ID match, most recently updated row (otherTC) is the base row.
	require.Equal(t, model.VideoResolutionV2160p, gotMovie.VideoResolution.VideoResolution)
	require.Equal(t, uint(99), gotMovie.Seeders.Uint)

	// Unlink without model answer preserves stored is_anime=true, and does not carry movie release_date to tv_show.
	animeRow := storedContentRow{
		TC: model.TorrentContent{
			ID:          h.String() + ":movie:tmdb:55",
			InfoHash:    h,
			ContentType: model.NewNullContentType(model.ContentTypeMovie),
			IsAnime:     true,
			ReleaseDate: model.NewDateFromParts(2021, 4, 5),
		},
	}
	gotUnlink := buildRematchedTorrentContent(
		model.Torrent{InfoHash: h, Name: "[SubsPlease] Harbor Watch - 14 (1080p).mkv", Size: 100},
		model.ContentTypeTvShow,
		nil,
		classification.ContentAttributes{ContentType: model.NewNullContentType(model.ContentTypeTvShow)},
		v1.Result{},
		false,
		[]storedContentRow{animeRow},
	)
	require.True(t, gotUnlink.IsAnime, "unlink without model answer or new work original language keeps stored is_anime")
	require.True(t, gotUnlink.ReleaseDate.IsNil(), "movie release_date must not carry over to tv_show unlink")
	require.True(t, gotUnlink.AnimeAbsoluteEpisode.Valid)
	require.Equal(t, uint(14), gotUnlink.AnimeAbsoluteEpisode.Uint)
}

type errReader struct {
	prefix string
	sent   bool
	err    error
}

func (e *errReader) Read(p []byte) (int, error) {
	if !e.sent {
		e.sent = true
		n := copy(p, e.prefix)
		return n, nil
	}
	return 0, e.err
}

func TestRunStreamStopsPromptlyOnIdlePipeAndHandlesReadError(t *testing.T) {
	r := &Rematcher{DAO: &dao.Query{}}

	// 1. Cancelling ctx while an idle pipe is blocked returns promptly without leaking a hang.
	pr, pw := io.Pipe()
	t.Cleanup(func() {
		_ = pw.Close()
		_ = pr.Close()
	})

	ctx, cancel := context.WithCancel(context.Background())
	var out bytes.Buffer
	done := make(chan struct{})
	var (
		summary RematchSummary
		runErr  error
	)
	go func() {
		defer close(done)
		summary, runErr = r.RunStream(ctx, pr, &out, false, 2)
	}()

	// Write one line (invalid json, completes without DB) so RunStream is actively
	// blocked waiting for a second line on the idle pipe.
	_, err := io.WriteString(pw, "{bad json}\n")
	require.NoError(t, err)
	time.Sleep(25 * time.Millisecond)
	cancel()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("RunStream blocked on idle pipe after context cancellation")
	}
	require.NoError(t, runErr)
	require.Equal(t, 1, summary.Total)
	require.Equal(t, 1, summary.Error)

	// 2. Read error is returned cleanly without data race.
	var errOut bytes.Buffer
	boom := errors.New("broken stream")
	sum2, err2 := r.RunStream(context.Background(), &errReader{prefix: "{bad}\n", err: boom}, &errOut, false, 2)
	require.ErrorIs(t, err2, boom)
	require.Equal(t, 1, sum2.Total)
	require.Equal(t, 1, sum2.Error)
}
