package join

import (
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// splitElements turns one fuzz string into the elements to join, cutting at
// each 0x01 byte so empty and repeated elements are reachable.
func splitElements(s string) []string {
	return strings.Split(s, "\x01")
}

func TestJoinMatchesStdlib(t *testing.T) {
	for _, elements := range [][]string{
		nil,
		{},
		{""},
		{"", ""},
		{"a"},
		{"/"},
		{"a", "b"},
		{"", "a"},
		{"a", ""},
		{"", "", "a", "", "b"},
		{"a/", "/b"},
		{"/", "a"},
		{"a", "/"},
		{"a", ".."},
		{"a", "../.."},
		{"/", ".."},
		{"a", ".", "b"},
		{"a//b", "c"},
		{"/root", "dir/./sub", "../file"},
		{"..", "a"},
		{"a", "b", "c", "d", "e", "f"},
		{"\x00", "a"},
	} {
		assert.Equal(t, path.Join(elements...), PathJoin(elements...), "PathJoin(%q)", elements)
		assert.Equal(t, filepath.Join(elements...), FilePathJoin(elements...), "FilePathJoin(%q)", elements)
	}
}

func FuzzJoinMatchesStdlib(f *testing.F) {
	for _, seed := range []string{
		"", "a", "a\x01b", "\x01a", "a\x01", "/\x01..", "a/\x01/b", "a\x01..\x01..",
		"\x01\x01a\x01\x01b", "root\x01dir/./sub\x01../file", "a//b\x01c",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, s string) {
		elements := splitElements(s)
		if got, want := PathJoin(elements...), path.Join(elements...); got != want {
			t.Fatalf("PathJoin(%q) = %q, want %q", elements, got, want)
		}
		if got, want := FilePathJoin(elements...), filepath.Join(elements...); got != want {
			t.Fatalf("FilePathJoin(%q) = %q, want %q", elements, got, want)
		}
	})
}

func TestJoinAllocs(t *testing.T) {
	// A clean result is the only allocation: the joined string.
	allocs := testing.AllocsPerRun(100, func() {
		_ = PathJoin("TV/Some Show Name (2019)/Season 01", "Some Show Name - S01E01.mkv")
	})
	assert.LessOrEqual(t, allocs, float64(1), "PathJoin")
	// FilePathJoin is filepath.Join, whose allocations differ by platform;
	// the budget was measured on Linux.
	if runtime.GOOS != "linux" {
		return
	}
	allocs = testing.AllocsPerRun(100, func() {
		_ = FilePathJoin("/mnt/media/TV/Some Show Name (2019)/Season 01", "Some Show Name - S01E01.mkv")
	})
	assert.LessOrEqual(t, allocs, float64(1), "FilePathJoin")
}

var joinSink string

func BenchmarkJoin(b *testing.B) {
	const dir = "TV/Some Show Name (2019)/Season 01"
	const leaf = "Some Show Name - S01E01 - Episode Title WEBDL-1080p.mkv"
	const root = "/mnt/media"
	const rel = dir + "/" + leaf
	b.Run("PathJoin", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			joinSink = PathJoin(dir, leaf)
		}
	})
	b.Run("FilePathJoin", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			joinSink = FilePathJoin(root, rel)
		}
	})
	b.Run("FilePathJoin3", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			joinSink = FilePathJoin(root, dir, leaf)
		}
	})
	b.Run("PathJoinUnclean", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			joinSink = PathJoin(dir+"/", "./"+leaf)
		}
	})
}
