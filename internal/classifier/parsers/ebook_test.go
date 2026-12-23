package parsers

import (
	"testing"
	"unicode/utf8"

	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/stretchr/testify/require"
)

func TestParseISBNValidationAndConversion(t *testing.T) {
	// Valid ISBN-13 (Dune)
	i13, i10 := ParseISBN("978-0-441-17271-9")
	require.Equal(t, "9780441172719", i13)
	require.Equal(t, "0441172717", i10)

	// Valid ISBN-10 converts canonically to ISBN-13
	i13, i10 = ParseISBN("0-441-17271-7")
	require.Equal(t, "9780441172719", i13)
	require.Equal(t, "0441172717", i10)

	// Valid ISBN-10 with trailing X check digit (The Pragmatic Programmer: 0-201-61622-X? Let's use 0-8044-2957-X)
	i13, i10 = ParseISBN("0-8044-2957-x")
	require.Equal(t, "9780804429573", i13)
	require.Equal(t, "080442957X", i10)

	// Valid 979 ISBN-13 has no ISBN-10 equivalent
	i13, i10 = ParseISBN("979-8-200-00001-2")
	require.Equal(t, "9798200000012", i13)
	require.Empty(t, i10)

	// Corrupted check digit must be rejected
	i13, i10 = ParseISBN("978-0-441-17271-0")
	require.Empty(t, i13)
	require.Empty(t, i10)

	i13, i10 = ParseISBN("0-441-17271-8")
	require.Empty(t, i13)
	require.Empty(t, i10)

	// Random 13-digit number not starting with 978/979 must be rejected
	i13, i10 = ParseISBN("1234567890128")
	require.Empty(t, i13)
	require.Empty(t, i10)
}

func TestParseEbookStructures(t *testing.T) {
	t.Run("author dash title with year and format", func(t *testing.T) {
		info := ParseEbook("Frank Herbert - Dune (1965) [EPUB] [English]", []model.TorrentFile{
			{Path: "Frank Herbert - Dune.epub", Size: 2_400_000},
		})
		require.Equal(t, "Frank Herbert", info.Author)
		require.Equal(t, "Dune", info.Title)
		require.Equal(t, model.Year(1965), info.Year)
		require.Equal(t, "epub", info.Format)
		require.True(t, info.Language.Valid)
		require.Equal(t, "en", info.Language.Language.ID())
	})

	t.Run("inverted author with series bracket", func(t *testing.T) {
		info := ParseEbook("Sanderson, Brandon - [Mistborn 01] - The Final Empire (2006) (Retail EPUB).epub", nil)
		require.Equal(t, "Brandon Sanderson", info.Author)
		require.Equal(t, "Mistborn", info.Series)
		require.Equal(t, "01", info.SeriesNumber)
		require.Equal(t, "The Final Empire", info.Title)
		require.Equal(t, model.Year(2006), info.Year)
		require.Equal(t, "epub", info.Format)
		require.False(t, info.Language.Valid, "unmarked Latin title must remain honest unknown")
	})

	t.Run("title by author with ISBN and inline series", func(t *testing.T) {
		info := ParseEbook("Dune (Dune Chronicles #1) by Frank Herbert [ISBN 978-0-441-17271-9] (AZW3)", nil)
		require.Equal(t, "Frank Herbert", info.Author)
		require.Equal(t, "Dune", info.Title)
		require.Equal(t, "Dune Chronicles", info.Series)
		require.Equal(t, "1", info.SeriesNumber)
		require.Equal(t, "9780441172719", info.ISBN13)
		require.Equal(t, "0441172717", info.ISBN10)
		require.Equal(t, "azw3", info.Format)
	})

	t.Run("title leading article swaps title and author", func(t *testing.T) {
		info := ParseEbook("The Great Gatsby - F. Scott Fitzgerald.epub", nil)
		require.Equal(t, "F. Scott Fitzgerald", info.Author)
		require.Equal(t, "The Great Gatsby", info.Title)
		require.Equal(t, "epub", info.Format)
	})

	t.Run("generic root folder falls back to primary book file", func(t *testing.T) {
		info := ParseEbook("ebook", []model.TorrentFile{
			{Path: "cover.jpg", Size: 80_000},
			{Path: "Ursula K. Le Guin - A Wizard of Earthsea (ISBN-10 0441172717).mobi", Size: 1_500_000},
		})
		require.Equal(t, "Ursula K. Le Guin", info.Author)
		require.Equal(t, "A Wizard of Earthsea", info.Title)
		require.Equal(t, "mobi", info.Format)
		require.Equal(t, "9780441172719", info.ISBN13)
	})

	t.Run("multi format bracket tag extracts primary format", func(t *testing.T) {
		info := ParseEbook("Andy Weir - Project Hail Mary (2021) [EPUB/MOBI]", nil)
		require.Equal(t, "Andy Weir", info.Author)
		require.Equal(t, "Project Hail Mary", info.Title)
		require.Equal(t, model.Year(2021), info.Year)
		require.Equal(t, "epub", info.Format)
	})

	t.Run("dash delimited year title 1984 is preserved", func(t *testing.T) {
		info := ParseEbook("George Orwell - 1984.epub", nil)
		require.Equal(t, "George Orwell", info.Author)
		require.Equal(t, "1984", info.Title)
		require.True(t, info.Year.IsNil())
	})

	t.Run("title containing word by keeps dash author structure", func(t *testing.T) {
		info := ParseEbook("Stephen King - Stand by Me.epub", nil)
		require.Equal(t, "Stephen King", info.Author)
		require.Equal(t, "Stand by Me", info.Title)
	})

	t.Run("exact isbn regex preserves adjacent publication year and underscore prefix", func(t *testing.T) {
		info := ParseEbook("Frank Herbert - Dune 9780441172719 1965.epub", nil)
		require.Equal(t, "9780441172719", info.ISBN13)
		require.Equal(t, model.Year(1965), info.Year)
		require.Equal(t, "Frank Herbert", info.Author)
		require.Equal(t, "Dune", info.Title)

		uInfo := ParseEbook("Frank_Herbert_-_Dune_ISBN_0441172717.epub", nil)
		require.Equal(t, "9780441172719", uInfo.ISBN13)
		require.Equal(t, "0441172717", uInfo.ISBN10)

		// Multi-byte UTF-8 punctuation before "ISBN" must never produce truncated UTF-8.
		emDash := ParseEbook("Frank Herbert - Dune—ISBN 9780441172719.epub", nil)
		require.Equal(t, "9780441172719", emDash.ISBN13)
		require.True(t, utf8.ValidString(emDash.Title))
		require.Equal(t, "Frank Herbert", emDash.Author)
		require.Equal(t, "Dune", emDash.Title)
	})

	t.Run("trailing multi word format tokens strip cleanly", func(t *testing.T) {
		info := ParseEbook("Frank Herbert - Dune EPUB Retail", nil)
		require.Equal(t, "Frank Herbert", info.Author)
		require.Equal(t, "Dune", info.Title)
		require.Equal(t, "epub", info.Format)
	})

	t.Run("generic volume tags and self named sequels stay in title", func(t *testing.T) {
		b2 := ParseEbook("Frank Herbert - Dune (Book 2).epub", nil)
		require.Equal(t, "Dune (Book 2)", b2.Title)
		require.Empty(t, b2.Series)

		s2 := ParseEbook("Frank Herbert - Dune (Dune #2).epub", nil)
		require.Equal(t, "Dune (Dune #2)", s2.Title)
		require.Empty(t, s2.Series)
	})
}

func TestParseEbookHonestLanguagePrecedence(t *testing.T) {
	cases := []struct {
		name      string
		wantValid bool
		wantLang  string
	}{
		{"Le Petit Prince.epub", false, ""},
		{"Stephen King - It.epub", false, ""},
		{"Alexis de Tocqueville - Democracy in America.epub", false, ""},
		{"Frank Herbert - Dune [English].epub", true, "en"},
		{"English Grammar (Spanish).epub", true, "es"},
		{"English Edition [FR].epub", true, "fr"},
		{"Война и мир [English].epub", true, "ru"},
		{"吾輩は猫である [English].epub", true, "ja"},
		{"三体 [English].epub", true, "zh"},
		{"Don Quijote (Spanish Edition).epub", true, "es"},
		{"Dune (French, EPUB) [English].epub", true, "fr"},
		{"Dune [ES/PDF] (English Edition).pdf", true, "es"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			info := ParseEbook(tc.name, nil)
			require.Equal(t, tc.wantValid, info.Language.Valid, "name=%q", tc.name)
			if tc.wantValid {
				require.Equal(t, tc.wantLang, info.Language.Language.ID(), "name=%q", tc.name)
			}
		})
	}
}
