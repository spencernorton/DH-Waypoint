package processors

import (
	"slices"
	"testing"
)

func TestInputUsesMetainfoOrderWithoutChangingStoredSource(t *testing.T) {
	n := int64(3)
	s := source{Name: "Invented Skyline", Size: 105, FileCount: &n, FilesStatus: "multi", Files: []sourceFile{
		{Path: "a.mkv", Size: 100, Index: 2},
		{Path: "y.srt", Size: 2, Index: 0},
		{Path: "z.srt", Size: 3, Index: 1},
	}}
	before := slices.Clone(s.Files)
	in := s.input(make([]byte, 20), "", false)
	if !in.FilesComplete || len(in.Files) != 3 || *in.FileCount != n {
		t.Fatal("lost part of the list")
	}
	for i, want := range []string{"y.srt", "z.srt", "a.mkv"} {
		if in.Files[i].Path != want {
			t.Errorf("file %d should be %q", i, want)
		}
	}
	if !slices.Equal(before, s.Files) {
		t.Fatal("changed the stored source")
	}
}
