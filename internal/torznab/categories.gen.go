package torznab

var categoriesMap = map[int]Category{
	1000: {
		ID:   1000,
		Name: "Console",
		Subcat: []Subcategory{
			{
				ID:   1010,
				Name: "Console/NDS",
			},
			{
				ID:   1020,
				Name: "Console/PSP",
			},
			{
				ID:   1030,
				Name: "Console/Wii",
			},
			{
				ID:   1040,
				Name: "Console/Xbox",
			},
			{
				ID:   1050,
				Name: "Console/Xbox 360",
			},
			{
				ID:   1080,
				Name: "Console/PS3",
			},
			{
				ID:   1090,
				Name: "Console/Other",
			},
			{
				ID:   1110,
				Name: "Console/3DS",
			},
			{
				ID:   1140,
				Name: "Console/Xbox One",
			},
			{
				ID:   1180,
				Name: "Console/PS4",
			},
		},
	},
	1010: {
		ID:     1010,
		Name:   "Console/NDS",
		Subcat: []Subcategory{},
	},
	1020: {
		ID:     1020,
		Name:   "Console/PSP",
		Subcat: []Subcategory{},
	},
	1030: {
		ID:     1030,
		Name:   "Console/Wii",
		Subcat: []Subcategory{},
	},
	1040: {
		ID:     1040,
		Name:   "Console/Xbox",
		Subcat: []Subcategory{},
	},
	1050: {
		ID:     1050,
		Name:   "Console/Xbox 360",
		Subcat: []Subcategory{},
	},
	1080: {
		ID:     1080,
		Name:   "Console/PS3",
		Subcat: []Subcategory{},
	},
	1090: {
		ID:     1090,
		Name:   "Console/Other",
		Subcat: []Subcategory{},
	},
	1110: {
		ID:     1110,
		Name:   "Console/3DS",
		Subcat: []Subcategory{},
	},
	1140: {
		ID:     1140,
		Name:   "Console/Xbox One",
		Subcat: []Subcategory{},
	},
	1180: {
		ID:     1180,
		Name:   "Console/PS4",
		Subcat: []Subcategory{},
	},
	2000: {
		ID:   2000,
		Name: "Movies",
		Subcat: []Subcategory{
			{
				ID:   2030,
				Name: "Movies/SD",
			},
			{
				ID:   2040,
				Name: "Movies/HD",
			},
			{
				ID:   2045,
				Name: "Movies/UHD",
			},
			{
				ID:   2060,
				Name: "Movies/3D",
			},
		},
	},
	2030: {
		ID:     2030,
		Name:   "Movies/SD",
		Subcat: []Subcategory{},
	},
	2040: {
		ID:     2040,
		Name:   "Movies/HD",
		Subcat: []Subcategory{},
	},
	2045: {
		ID:     2045,
		Name:   "Movies/UHD",
		Subcat: []Subcategory{},
	},
	2060: {
		ID:     2060,
		Name:   "Movies/3D",
		Subcat: []Subcategory{},
	},
	3000: {
		ID:   3000,
		Name: "Audio",
		Subcat: []Subcategory{
			{
				ID:   3030,
				Name: "Audio/Audiobook",
			},
		},
	},
	3030: {
		ID:     3030,
		Name:   "Audio/Audiobook",
		Subcat: []Subcategory{},
	},
	4000: {
		ID:   4000,
		Name: "PC",
		Subcat: []Subcategory{
			{
				ID:   4050,
				Name: "PC/Games",
			},
		},
	},
	4050: {
		ID:     4050,
		Name:   "PC/Games",
		Subcat: []Subcategory{},
	},
	5000: {
		ID:   5000,
		Name: "TV",
		Subcat: []Subcategory{
			{
				ID:   5030,
				Name: "TV/SD",
			},
			{
				ID:   5040,
				Name: "TV/HD",
			},
			{
				ID:   5045,
				Name: "TV/UHD",
			},
			{
				ID:   5070,
				Name: "TV/Anime",
			},
		},
	},
	5030: {
		ID:     5030,
		Name:   "TV/SD",
		Subcat: []Subcategory{},
	},
	5040: {
		ID:     5040,
		Name:   "TV/HD",
		Subcat: []Subcategory{},
	},
	5045: {
		ID:     5045,
		Name:   "TV/UHD",
		Subcat: []Subcategory{},
	},
	5070: {
		ID:     5070,
		Name:   "TV/Anime",
		Subcat: []Subcategory{},
	},
	6000: {
		ID:   6000,
		Name: "XXX",
		Subcat: []Subcategory{
			{
				ID:   6070,
				Name: "XXX/Other",
			},
		},
	},
	6070: {
		ID:     6070,
		Name:   "XXX/Other",
		Subcat: []Subcategory{},
	},
	7000: {
		ID:   7000,
		Name: "Books",
		Subcat: []Subcategory{
			{
				ID:   7020,
				Name: "Books/EBook",
			},
			{
				ID:   7030,
				Name: "Books/Comics",
			},
		},
	},
	7020: {
		ID:     7020,
		Name:   "Books/EBook",
		Subcat: []Subcategory{},
	},
	7030: {
		ID:     7030,
		Name:   "Books/Comics",
		Subcat: []Subcategory{},
	},
	8000: {
		ID:     8000,
		Name:   "Other",
		Subcat: []Subcategory{},
	},
}

var (
	CategoryConsole        = categoriesMap[1000]
	CategoryConsoleNDS     = categoriesMap[1010]
	CategoryConsolePSP     = categoriesMap[1020]
	CategoryConsoleWii     = categoriesMap[1030]
	CategoryConsoleXbox    = categoriesMap[1040]
	CategoryConsoleXbox360 = categoriesMap[1050]
	CategoryConsolePS3     = categoriesMap[1080]
	CategoryConsoleOther   = categoriesMap[1090]
	CategoryConsole3DS     = categoriesMap[1110]
	CategoryConsoleXboxOne = categoriesMap[1140]
	CategoryConsolePS4     = categoriesMap[1180]
	CategoryMovies         = categoriesMap[2000]
	CategoryMoviesSD       = categoriesMap[2030]
	CategoryMoviesHD       = categoriesMap[2040]
	CategoryMoviesUHD      = categoriesMap[2045]
	CategoryMovies3D       = categoriesMap[2060]
	CategoryAudio          = categoriesMap[3000]
	CategoryAudioAudiobook = categoriesMap[3030]
	CategoryPC             = categoriesMap[4000]
	CategoryPCGames        = categoriesMap[4050]
	CategoryTV             = categoriesMap[5000]
	CategoryTVSD           = categoriesMap[5030]
	CategoryTVHD           = categoriesMap[5040]
	CategoryTVUHD          = categoriesMap[5045]
	CategoryTVAnime        = categoriesMap[5070]
	CategoryXXX            = categoriesMap[6000]
	CategoryXXXOther       = categoriesMap[6070]
	CategoryBooks          = categoriesMap[7000]
	CategoryBooksEBook     = categoriesMap[7020]
	CategoryBooksComics    = categoriesMap[7030]
	CategoryOther          = categoriesMap[8000]
)

var TopLevelCategories = []Category{
	CategoryConsole,
	CategoryMovies,
	CategoryAudio,
	CategoryPC,
	CategoryTV,
	CategoryXXX,
	CategoryBooks,
	CategoryOther,
}
