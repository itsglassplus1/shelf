//go:build linux && amd64

package main

// Performance measurements. Not part of the test suite: every Test here is
// skipped unless its environment variable is set, and benchmarks only run
// with -bench.
//
// CPU-bound request paths, synthetic data, no disk:
//
//	go test -run '^$' -bench . -benchmem -cpu 1,4
//
// Memory footprints of the in-memory caches, and checks that optimized code
// gives the same results as what it replaced (old* functions):
//
//	SHELF_BENCH=1 go test -run 'TestBench' -v
//
// A real library, read-only; data goes to temp dirs. File contents are
// dropped from the page cache (fadvise DONTNEED, no root needed) before each
// timed read, so reads are cold; directory and inode metadata stay cached.
//
//	SHELF_BENCH_LIBRARY=/path/to/library SHELF_BENCH_CATEGORIES=comics/marvel \
//	    go test -run 'TestReal' -v -timeout 2h
//
// SHELF_BENCH_SLOW=1 adds TestRealFirstStart (reads every chapter's metadata).

import (
	"archive/zip"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/nwaples/rardecode/v2"
)

func benchQuiet(tb testing.TB) {
	log.SetOutput(io.Discard)
	tb.Cleanup(func() { log.SetOutput(os.Stderr) })
}

// discardWriter is a ResponseWriter that only counts bytes.
type discardWriter struct {
	h http.Header
	n int
}

func (d *discardWriter) Header() http.Header         { return d.h }
func (d *discardWriter) Write(p []byte) (int, error) { d.n += len(p); return len(p), nil }
func (d *discardWriter) WriteHeader(int)             {}

func serve(h http.Handler, method, url, body string) int {
	var r io.Reader
	if body != "" {
		r = strings.NewReader(body)
	}
	w := &discardWriter{h: http.Header{}}
	h.ServeHTTP(w, httptest.NewRequest(method, url, r))
	return w.n
}

// benchCatalog makes a catalog serving exactly these series, with no
// library checks (watching is set, so browse requests don't rescan).
func benchCatalog(series []*Series) *Catalog {
	c := &Catalog{
		pages: pageCache{m: map[string]*bookPages{}},
		infos: infoCache{m: map[string]*cachedInfo{}},
	}
	c.setSeries(series)
	c.watching = true
	return c
}

func (c *Catalog) setSeries(series []*Series) {
	idx := &index{seriesByID: map[string]*Series{}, booksByID: map[string]*Book{}, catMtimes: map[string]time.Time{}}
	for _, s := range series {
		idx.series = append(idx.series, s)
		idx.seriesByID[s.ID] = s
		for _, b := range s.Books {
			idx.booksByID[b.ID] = b
		}
	}
	sortByTitle(idx.series)
	c.mu.Lock()
	c.idx = idx
	c.mu.Unlock()
}

// ---- series list -----------------------------------------------------------

var benchGenres = []string{"Action", "Adventure", "Comedy", "Drama", "Fantasy", "Horror", "Romance", "Sci-Fi", "Slice of Life", "Mystery"}

func synthSeries(n int) []*Series {
	base := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	out := make([]*Series, n)
	for i := range out {
		name := fmt.Sprintf("Series Title Number %d", (i*7919)%n)
		out[i] = &Series{
			ID: makeID("series", name), Name: name, LibraryID: fmt.Sprintf("lib%d", i%3),
			DirMtime: base, Created: base.Add(time.Duration(i) * time.Hour),
			Modified: base.Add(time.Duration((i*31)%n) * time.Hour),
			Meta: seriesMeta{
				Title: name, Summary: strings.Repeat("A summary sentence. ", 30), Status: "ONGOING",
				Genres: []string{benchGenres[i%10], benchGenres[(i+3)%10]}, Tags: []string{"tag"},
				Authors: []authorDTO{
					{Name: fmt.Sprint("Writer ", i%50), Role: "writer"},
					{Name: fmt.Sprint("Artist ", i%70), Role: "penciller"},
					{Name: "Colorist", Role: "colorist"},
				},
			},
		}
	}
	return out
}

// Bodies as the Komga extension builds them (Komga.kt): deleted=false, the
// default libraries, then one anyOf per filter.
const (
	libsCond        = `{"deleted":{"operator":"isFalse"}},{"anyOf":[{"libraryId":{"operator":"is","value":"lib0"}},{"libraryId":{"operator":"is","value":"lib1"}},{"libraryId":{"operator":"is","value":"lib2"}}]}`
	browseBody      = `{"condition":{"allOf":[` + libsCond + `]},"fullTextSearch":null}`
	genreBody       = `{"condition":{"allOf":[` + libsCond + `,{"anyOf":[{"genre":{"operator":"is","value":"Drama"}}]}]},"fullTextSearch":null}`
	searchQueryBody = `{"condition":{"allOf":[` + libsCond + `]},"fullTextSearch":"title number 1"}`
)

// BenchmarkSeriesList is one page (20, the extension's default) of the
// series list, through the HTTP handler.
func BenchmarkSeriesList(b *testing.B) {
	benchQuiet(b)
	for _, n := range []int{500, 2000, 10000} {
		h := newServer(benchCatalog(synthSeries(n)), nil)
		for _, tc := range []struct{ name, query, body string }{
			{"popular", "page=0&sort=metadata.titleSort,asc", browseBody},
			{"latest", "page=0&sort=lastModifiedDate,desc", browseBody},
			{"genre", "page=0&sort=metadata.titleSort,asc", genreBody},
			{"search", "page=0&sort=relevance,asc", searchQueryBody},
			{"page10", "page=10&sort=metadata.titleSort,asc", browseBody},
		} {
			b.Run(fmt.Sprintf("series=%d/%s", n, tc.name), func(b *testing.B) {
				for i := 0; i < b.N; i++ {
					serve(h, "POST", "/api/v1/series/list?"+tc.query, tc.body)
				}
			})
		}
	}
}

// BenchmarkSeriesListParts splits a 2000-series "genre" page into its steps.
func BenchmarkSeriesListParts(b *testing.B) {
	series := synthSeries(2000)
	var body condBody
	json.Unmarshal([]byte(genreBody), &body)
	b.Run("evalCondition-all", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			for _, s := range series {
				evalCondition(body.Condition, s)
			}
		}
	})
	b.Run("matchesTerms-all-nosearch", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			for _, s := range series {
				matchesTerms(s.Meta.Title+"\n"+s.Name, nil)
			}
		}
	})
	b.Run("sortTitle", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			sortSeries(slices.Clone(series), "metadata.titleSort,asc")
		}
	})
	b.Run("toSeriesDTO-all", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			for _, s := range series {
				_ = toSeriesDTO(s)
			}
		}
	})
	b.Run("toSeriesDTO+json-20", func(b *testing.B) {
		w := &discardWriter{h: http.Header{}}
		for i := 0; i < b.N; i++ {
			out := make([]seriesDTO, 20)
			for j := range out {
				out[j] = toSeriesDTO(series[j])
			}
			writeJSON(w, paginate(out, 0, 20))
		}
	})
}

type condBody struct {
	Condition json.RawMessage `json:"condition"`
}

// ---- chapter list ----------------------------------------------------------

// synthChapterSeries makes a series of n empty chapter files (so stats are
// real) in dir. style "mihon": Mihon download names with cached ComicInfo
// that has a Number; "names": hand-collected comics, metadata ignored, so
// numbers come from the file names.
func synthChapterSeries(tb testing.TB, c *Catalog, dir string, n int, style string) *Series {
	title := "Amazing Hero"
	s := &Series{ID: makeID("series", title), Name: title, Dir: dir, LibraryID: "lib0", Meta: seriesMeta{Title: title}}
	base := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < n; i++ {
		var fname string
		if style == "mihon" {
			fname = fmt.Sprintf("Some Scans_Vol.%d Ch.%d - The Chapter Title %d.cbz", i/10+1, i+1, i+1)
		} else {
			fname = fmt.Sprintf("Amazing Hero %03d (%d) (Digital) (Some-Empire).cbz", i+1, 1963+i/12)
		}
		p := filepath.Join(dir, fname)
		if err := os.WriteFile(p, nil, 0o644); err != nil {
			tb.Fatal(err)
		}
		s.Books = append(s.Books, &Book{
			ID: makeID("book", title, fname), Title: strings.TrimSuffix(fname, ".cbz"), Path: p,
			Size: 30 << 20, Modified: base, Number: i + 1, Series: s,
		})
	}
	s.IgnoreChapterMeta = style != "mihon"
	if style == "mihon" {
		for i, bk := range s.Books {
			fi, _ := os.Stat(bk.Path)
			c.infos.m[bk.ID] = &cachedInfo{ModTime: fi.ModTime(), Size: fi.Size(), Info: &chapterMeta{
				Title: fmt.Sprintf("Vol.%d Ch.%d - The Chapter Title %d", i/10+1, i+1, i+1), Number: fmt.Sprint(i + 1),
				Translators: []string{"Some Scans"}, ReleaseDate: "2021-03-04",
				Authors: []authorDTO{{Name: "Author", Role: "writer"}, {Name: "Artist", Role: "penciller"}},
			}}
		}
	}
	return s
}

// BenchmarkChapterList is GET /series/{id}/books, what Mihon and Suwayomi
// call for every followed series in a library update.
func BenchmarkChapterList(b *testing.B) {
	benchQuiet(b)
	for _, n := range []int{100, 1000} {
		for _, style := range []string{"mihon", "names", "mihon-dirty50k"} {
			b.Run(fmt.Sprintf("chapters=%d/%s", n, style), func(b *testing.B) {
				c := benchCatalog(nil)
				s := synthChapterSeries(b, c, b.TempDir(), n, strings.TrimSuffix(style, "-dirty50k"))
				c.setSeries([]*Series{s})
				dirty := strings.HasSuffix(style, "-dirty50k")
				if dirty {
					// 50k other chapters' metadata, as during warmInfos on a big library.
					c.infos.file = filepath.Join(b.TempDir(), "chapters.json")
					fillInfos(c.infos.m, 50000)
				}
				url := "/api/v1/series/" + s.ID + "/books?unpaged=true&media_status=READY&deleted=false"
				serve(newServer(c, nil), "GET", url, "") // first numbering is logged
				h := newServer(c, nil)
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					if dirty {
						c.infos.mu.Lock()
						c.infos.dirty = true // warmInfos read another chapter meanwhile
						c.infos.mu.Unlock()
					}
					serve(h, "GET", url, "")
				}
			})
		}
	}
}

// BenchmarkChapterNumbering is the numbering and title steps alone (no
// stats, no JSON), for 1000 chapters.
func BenchmarkChapterNumbering(b *testing.B) {
	benchQuiet(b)
	for _, style := range []string{"mihon", "names"} {
		b.Run(style, func(b *testing.B) {
			c := benchCatalog(nil)
			s := synthChapterSeries(b, c, b.TempDir(), 1000, style)
			base := c.chapters(s)
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				out := slices.Clone(base)
				for j := range out {
					out[j].title = out[j].Book.Title
					if out[j].info != nil && out[j].info.Title != "" {
						out[j].title = out[j].info.Title
					}
				}
				chapterNumbers(s.Meta.Title, out)
				uniqueTitles(out)
			}
		})
	}
}

// ---- chapters.json ---------------------------------------------------------

// mihonInfo is chapter i's ComicInfo as Mihon writes it: the series'
// summary, genres and so on in every chapter.
func mihonInfo(i int) *comicInfo {
	series := i / 200
	return &comicInfo{
		Title: fmt.Sprintf("Vol.%d Ch.%d - The Chapter Title", i%200/10+1, i%200+1), Number: fmt.Sprint(i%200 + 1),
		Translators: []string{"Some Scans"}, ReleaseDate: "2021-03-04",
		Authors: []authorDTO{{Name: "Author Name", Role: "writer"}, {Name: "Artist Name", Role: "penciller"}},
		Series:  fmt.Sprintf("Series Number %d", series),
		Summary: fmt.Sprintf("Series %d. ", series) + strings.Repeat("Lorem ipsum dolor sit amet, consectetur adipiscing elit. ", 14),
		Status:  "ONGOING", Genres: []string{"Action", "Adventure", "Fantasy", "Shounen", "Manga", "Drama"}, Tags: []string{},
	}
}

var benchInfoMod = time.Date(2021, 3, 4, 5, 6, 7, 0, time.UTC)

// fillInfos adds n chapters' metadata, as kept now.
func fillInfos(m map[string]*cachedInfo, n int) {
	for i := 0; i < n; i++ {
		m[fmt.Sprintf("BOOK%06d", i)] = &cachedInfo{ModTime: benchInfoMod, Size: 30 << 20, Info: chapterMetaOf(mihonInfo(i))}
	}
}

// oldInfoFile is chapters.json for n chapters as shelf saved it before
// chapterMeta: the whole comicInfo of every chapter.
func oldInfoFile(n int) []byte {
	type oldEntry struct {
		ModTime time.Time  `json:"modTime"`
		Size    int64      `json:"size"`
		Info    *comicInfo `json:"info"`
	}
	chapters := map[string]oldEntry{}
	for i := 0; i < n; i++ {
		chapters[fmt.Sprintf("BOOK%06d", i)] = oldEntry{benchInfoMod, 30 << 20, mihonInfo(i)}
	}
	data, _ := json.Marshal(map[string]any{"version": infoVersion, "chapters": chapters})
	return data
}

// BenchmarkInfoSave is one save of chapters.json: what warmInfos does every
// 10 s, and a chapter-list request does when metadata was read meanwhile.
func BenchmarkInfoSave(b *testing.B) {
	for _, n := range []int{2000, 50000} {
		b.Run(fmt.Sprint("chapters=", n), func(b *testing.B) {
			ic := &infoCache{file: filepath.Join(b.TempDir(), "chapters.json"), m: map[string]*cachedInfo{}}
			fillInfos(ic.m, n)
			for i := 0; i < b.N; i++ {
				ic.dirty = true
				ic.save()
			}
			if fi, err := os.Stat(ic.file); err == nil {
				b.ReportMetric(float64(fi.Size())/1e6, "file-MB")
			}
		})
	}
}

// ---- memory footprints -----------------------------------------------------

func heapAfterGC() uint64 {
	runtime.GC()
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.HeapAlloc
}

func needBench(t *testing.T) {
	if os.Getenv("SHELF_BENCH") == "" {
		t.Skip("set SHELF_BENCH=1")
	}
}

// TestBenchInfoFootprint: 50k chapters of Mihon downloads: chapters.json
// as an older shelf saved it, loading it (time, heap), and the file as
// saved now.
func TestBenchInfoFootprint(t *testing.T) {
	needBench(t)
	benchQuiet(t)
	file := filepath.Join(t.TempDir(), "chapters.json")
	if err := os.WriteFile(file, oldInfoFile(50000), 0o600); err != nil {
		t.Fatal(err)
	}
	measureLoad := func(what string) *infoCache {
		fi, err := os.Stat(file)
		if err != nil {
			t.Fatal(err)
		}
		before := heapAfterGC()
		ic := &infoCache{file: file, m: map[string]*cachedInfo{}}
		start := time.Now()
		ic.load()
		load := time.Since(start)
		heap := heapAfterGC() - before
		t.Logf("%s: file %.1f MB, %d chapters loaded in %v, heap %.1f MB",
			what, float64(fi.Size())/1e6, len(ic.m), load.Round(time.Millisecond), float64(heap)/1e6)
		return ic
	}
	ic := measureLoad("old chapters.json")
	ic.dirty = true
	start := time.Now()
	ic.save()
	t.Logf("saved as now in %v", time.Since(start).Round(time.Millisecond))
	ic = nil
	measureLoad("new chapters.json")
}

// TestBenchPageCacheFootprint: heap held by the page-list cache when full
// (pageCacheMax chapters of 200 pages).
func TestBenchPageCacheFootprint(t *testing.T) {
	needBench(t)
	benchQuiet(t)
	p := filepath.Join(t.TempDir(), "chapter.cbz")
	f, _ := os.Create(p)
	zw := zip.NewWriter(f)
	for i := 1; i <= 200; i++ {
		w, _ := zw.CreateHeader(&zip.FileHeader{Name: fmt.Sprintf("Amazing Hero 012 (1964)/page_%03d.jpg", i), Method: zip.Store})
		w.Write([]byte("\xff\xd8\xff"))
	}
	zw.Close()
	f.Close()

	c := benchCatalog(nil)
	before := heapAfterGC()
	for i := 0; i < pageCacheMax; i++ {
		b := &Book{ID: fmt.Sprintf("BOOK%06d", i), Path: p}
		if _, err := c.pagesFor(b); err != nil {
			t.Fatal(err)
		}
	}
	c.zips.closeIdle(true)
	heap := heapAfterGC() - before
	runtime.KeepAlive(c)
	t.Logf("page-list cache with %d zip chapters x 200 pages: %.1f MB heap (%.0f B per page)",
		len(c.pages.m), float64(heap)/1e6, float64(heap)/float64(pageCacheMax*200))
}

// ---- real library ----------------------------------------------------------

// evictFile drops a file's contents from the page cache, so the next read
// comes from the disk.
func evictFile(tb testing.TB, p string) {
	f, err := os.Open(p)
	if err != nil {
		tb.Fatal(err)
	}
	defer f.Close()
	const posixFadvDontneed = 4
	if _, _, e := syscall.Syscall6(syscall.SYS_FADVISE64, f.Fd(), 0, 0, posixFadvDontneed, 0, 0); e != 0 {
		tb.Fatal(e)
	}
}

func realConfig(t *testing.T, ignore bool) config {
	lib := os.Getenv("SHELF_BENCH_LIBRARY")
	if lib == "" {
		t.Skip("set SHELF_BENCH_LIBRARY (and SHELF_BENCH_CATEGORIES) to time a real library")
	}
	cats := splitFolders(os.Getenv("SHELF_BENCH_CATEGORIES"))
	if len(cats) == 0 {
		t.Fatal("set SHELF_BENCH_CATEGORIES")
	}
	data := t.TempDir()
	cfg := config{
		root: lib, dataDir: data, categories: cats,
		cacheDir: filepath.Join(data, "cache"), seriesDir: filepath.Join(data, "series"),
		infoFile: filepath.Join(data, "chapters.json"), cacheMax: 2048 << 20,
	}
	if ignore {
		cfg.ignoreMeta = cats
	}
	return cfg
}

// realCatalog scans the library as shelf does at startup.
func realCatalog(t *testing.T, ignore bool) (*Catalog, time.Duration) {
	c := newCatalog(realConfig(t, ignore))
	start := time.Now()
	if err := c.refresh(); err != nil {
		t.Fatal(err)
	}
	c.watching = true
	return c, time.Since(start)
}

func allBooks(c *Catalog) (out []*Book) {
	for _, s := range c.current().series {
		out = append(out, s.Books...)
	}
	return out
}

func drain(p *openedPage, err error) error {
	if err != nil {
		return err
	}
	defer p.Close()
	_, err = io.Copy(io.Discard, p)
	return err
}

func msec(d time.Duration) string { return fmt.Sprintf("%.1f", float64(d.Microseconds())/1000) }

func median(ds []time.Duration) time.Duration {
	if len(ds) == 0 {
		return 0
	}
	s := slices.Clone(ds)
	slices.Sort(s)
	return s[len(s)/2]
}

// spread picks up to n items evenly from list.
func spread[T any](list []T, n int) []T {
	if len(list) <= n {
		return list
	}
	out := make([]T, n)
	for i := range out {
		out[i] = list[i*len(list)/n]
	}
	return out
}

func booksByExt(books []*Book, ext string) (out []*Book) {
	for _, b := range books {
		if strings.EqualFold(filepath.Ext(b.Path), ext) {
			out = append(out, b)
		}
	}
	return out
}

// TestReal1Evict checks that evicting works: a large chapter read warm,
// then after evicting it. Also wakes a sleeping disk before the timings.
func TestReal1Evict(t *testing.T) {
	c, _ := realCatalog(t, true)
	var big *Book
	for _, b := range allBooks(c) {
		if !b.IsDir && (big == nil || b.Size > big.Size) {
			big = b
		}
	}
	read := func() time.Duration {
		start := time.Now()
		f, err := os.Open(big.Path)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, f)
		f.Close()
		return time.Since(start)
	}
	read()
	warm := read()
	evictFile(t, big.Path)
	cold := read()
	mb := float64(big.Size) / 1e6
	t.Logf("%s (%.0f MB): warm %v (%.0f MB/s), evicted %v (%.0f MB/s)",
		filepath.Base(big.Path), mb, warm.Round(time.Millisecond), mb/warm.Seconds(), cold.Round(time.Millisecond), mb/cold.Seconds())
	if cold < 3*warm {
		t.Errorf("evicting did not make the read slower: timings below may be warm")
	}
}

// TestReal2Scan: startup scan (metadata ignored, like the live setup) and
// one tick of the watch loop.
func TestReal2Scan(t *testing.T) {
	var c *Catalog
	for i := 0; i < 3; i++ {
		var d time.Duration
		c, d = realCatalog(t, true)
		t.Logf("scan %d: %v", i+1, d.Round(time.Millisecond))
	}
	idx := c.current()
	books := len(allBooks(c))
	const n = 200
	start := time.Now()
	for i := 0; i < n; i++ {
		c.changed()
	}
	t.Logf("%d series, %d chapters; watch-loop check (every 5 s while in use): %v, %d stats",
		len(idx.series), books, (time.Since(start) / n).Round(time.Microsecond), len(idx.catMtimes)+2*len(idx.series))
}

// TestReal3ColdChapterOpen times, per sampled chapter, from a cold file
// cache: reading its ComicInfo, its cover (page 1 as for a thumbnail),
// opening it to read (page 1: zip listed in place, RAR unpacked whole), and
// then page 2. For RARs also listing its headers, which serving pages in
// place would need instead of unpacking.
func TestReal3ColdChapterOpen(t *testing.T) {
	benchQuiet(t)
	c, _ := realCatalog(t, true)
	books := allBooks(c)
	sample := append(spread(booksByExt(books, ".cbz"), 12), spread(booksByExt(books, ".cbr"), 12)...)
	type row struct {
		format                    string
		info, list, cover, p1, p2 time.Duration
	}
	rows := map[string][]row{}
	t.Logf("%-6s %7s %6s %5s %8s %8s %8s %9s %8s  %s", "format", "MB", "files", "solid", "info ms", "list ms", "cover ms", "read p1 ms", "p2 ms", "chapter")
	for i, b := range sample {
		format, err := archiveFormat(b.Path)
		if err != nil {
			t.Logf("skip %s: %v", b.Path, err)
			continue
		}
		var r row
		r.format = format
		reset := func() {
			c.forgetPages(b)
			c.zips.forget(b)
			evictFile(t, b.Path)
		}

		reset()
		start := time.Now()
		if _, err := readBookComicInfo(b); err != nil {
			t.Logf("%s: ComicInfo: %v", b.Path, err)
		}
		r.info = time.Since(start)

		files, solid := 0, false
		if format == "rar" {
			reset()
			start = time.Now()
			list, err := rardecode.List(b.Path, rardecode.MaxDictionarySize(rarMaxDictMem))
			r.list = time.Since(start)
			if err != nil {
				t.Logf("%s: list: %v", b.Path, err)
			}
			files = len(list)
			for _, f := range list {
				solid = solid || f.Solid
			}
		}

		reset()
		start = time.Now()
		if err := drain(c.firstPage(b)); err != nil {
			t.Logf("%s: cover: %v", b.Path, err)
		}
		r.cover = time.Since(start)

		reset()
		c.rar = newRarCache(filepath.Join(t.TempDir(), fmt.Sprint(i)), 2048<<20)
		start = time.Now()
		if err := drain(c.openPage(b, 1)); err != nil {
			t.Logf("%s: page 1: %v", b.Path, err)
		}
		r.p1 = time.Since(start)
		if pages, err := c.pagesFor(b); err == nil && format == "zip" {
			files = len(pages)
		}
		start = time.Now()
		drain(c.openPage(b, 2))
		r.p2 = time.Since(start)

		rows[format] = append(rows[format], r)
		t.Logf("%-6s %7.1f %6d %5v %8s %8s %8s %9s %8s  %s", format, float64(b.Size)/1e6, files, solid,
			msec(r.info), msec(r.list), msec(r.cover), msec(r.p1), msec(r.p2), filepath.Base(b.Path))
	}
	for _, format := range []string{"zip", "rar"} {
		var info, list, cover, p1, p2 []time.Duration
		for _, r := range rows[format] {
			info, list, cover, p1, p2 = append(info, r.info), append(list, r.list), append(cover, r.cover), append(p1, r.p1), append(p2, r.p2)
		}
		t.Logf("median %s (%d): info %s ms, list %s ms, cover %s ms, read p1 %s ms, p2 %s ms", format, len(rows[format]),
			msec(median(info)), msec(median(list)), msec(median(cover)), msec(median(p1)), msec(median(p2)))
	}
}

// TestReal4CoverConcurrency: first pages (covers) of 16 series from a cold
// file cache, one at a time against all at once, as a grid of new series
// asks for them.
func TestReal4CoverConcurrency(t *testing.T) {
	benchQuiet(t)
	c, _ := realCatalog(t, true)
	var firsts []*Book
	for _, s := range c.current().series {
		if len(s.Books) > 0 {
			firsts = append(firsts, s.Books[0])
		}
	}
	firsts = spread(firsts, 16)
	formats := map[string]int{}
	for _, b := range firsts {
		f, _ := archiveFormat(b.Path)
		formats[f]++
		drain(c.firstPage(b)) // inodes and directories cached for every round
	}
	reset := func() {
		c.pages.mu.Lock()
		c.pages.m = map[string]*bookPages{}
		c.pages.mu.Unlock()
		c.zips.closeIdle(true)
		for _, b := range firsts {
			evictFile(t, b.Path)
		}
	}
	t.Logf("%d covers: %v", len(firsts), formats)
	for _, concurrent := range []bool{false, true, false, true} {
		reset()
		var mu sync.Mutex
		var each []time.Duration
		start := time.Now()
		one := func(b *Book) {
			if err := drain(c.firstPage(b)); err != nil {
				t.Logf("%s: %v", b.Path, err)
			}
			mu.Lock()
			each = append(each, time.Since(start))
			mu.Unlock()
		}
		if concurrent {
			var wg sync.WaitGroup
			for _, b := range firsts {
				wg.Add(1)
				go func(b *Book) { defer wg.Done(); one(b) }(b)
			}
			wg.Wait()
		} else {
			for _, b := range firsts {
				one(b)
			}
		}
		t.Logf("concurrent=%-5v all done %v; half of the covers shown after %v",
			concurrent, time.Since(start).Round(time.Millisecond), median(each).Round(time.Millisecond))
	}
}

// TestReal5ZipLockStall: page 2 of an open zip chapter, alone and while
// another zip chapter is being opened from a cold cache (zipCache holds
// its lock while opening).
func TestReal5ZipLockStall(t *testing.T) {
	benchQuiet(t)
	c, _ := realCatalog(t, true)
	var zips []*Book
	for _, b := range spread(booksByExt(allBooks(c), ".cbz"), 40) {
		if f, _ := archiveFormat(b.Path); f == "zip" {
			zips = append(zips, b)
		}
	}
	zips = spread(zips, 13)
	a := zips[0]
	drain(c.openPage(a, 2))
	var alone, during, opens []time.Duration
	for i := 0; i < 20; i++ {
		start := time.Now()
		drain(c.openPage(a, 2))
		alone = append(alone, time.Since(start))
	}
	for _, other := range zips[1:] {
		c.zips.forget(other)
		evictFile(t, other.Path)
		started := make(chan struct{})
		var open time.Duration
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			start := time.Now()
			close(started)
			_, release, err := c.zips.acquire(other)
			open = time.Since(start)
			if err == nil {
				release()
				c.zips.forget(other)
			}
		}()
		<-started
		time.Sleep(time.Millisecond)
		start := time.Now()
		drain(c.openPage(a, 2))
		during = append(during, time.Since(start))
		wg.Wait()
		opens = append(opens, open)
	}
	t.Logf("page of an open zip: alone median %s ms; while another zip opens cold: median %s ms, max %s ms (cold opens: median %s ms)",
		msec(median(alone)), msec(median(during)), msec(slices.Max(during)), msec(median(opens)))
}

// TestReal6LargestSeries: the series with the most chapters, metadata read
// (not ignored): scanning it cold, the first chapter list (reads every
// chapter's ComicInfo), then the list warm, after a restart, and with
// metadata ignored.
func TestReal6LargestSeries(t *testing.T) {
	benchQuiet(t)
	cfg := realConfig(t, false)
	var dir, name string
	most := -1
	for _, cat := range cfg.categories {
		entries, _ := os.ReadDir(filepath.Join(cfg.root, cat))
		for _, e := range entries {
			p := filepath.Join(cfg.root, cat, e.Name())
			if sub, err := os.ReadDir(p); err == nil && e.IsDir() && len(sub) > most {
				dir, name, most = p, e.Name(), len(sub)
			}
		}
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if !e.IsDir() {
			evictFile(t, filepath.Join(dir, e.Name()))
		}
	}
	scan := func(c *Catalog) (*Series, time.Duration) {
		fi, _ := os.Stat(dir)
		start := time.Now()
		s, err := scanSeries(dir, name, "lib", fi.ModTime(), false, c.seriesRoot, c.chapterInfo)
		if err != nil {
			t.Fatal(err)
		}
		c.setSeries([]*Series{s})
		c.watching = true
		return s, time.Since(start)
	}
	list := func(c *Catalog, s *Series, n int) time.Duration {
		h := newServer(c, nil)
		start := time.Now()
		for i := 0; i < n; i++ {
			serve(h, "GET", "/api/v1/series/"+s.ID+"/books?unpaged=true", "")
		}
		return time.Since(start) / time.Duration(n)
	}

	c := newCatalog(cfg)
	s, d := scan(c)
	t.Logf("%q: %d chapters (%d .cbr)", name, len(s.Books), len(booksByExt(s.Books, ".cbr")))
	t.Logf("scan, cold (series metadata searched newest first): %v", d.Round(time.Millisecond))
	t.Logf("first chapter list, cold (reads every chapter's ComicInfo): %v", list(c, s, 1).Round(time.Millisecond))
	withInfo := 0
	for _, b := range s.Books {
		if c.chapterInfo(b) != nil {
			withInfo++
		}
	}
	t.Logf("chapters with ComicInfo: %d of %d", withInfo, len(s.Books))
	t.Logf("chapter list, warm: %v", list(c, s, 20).Round(time.Microsecond))

	c.infos.save()
	c2 := newCatalog(cfg) // restart: loads chapters.json
	s2, _ := scan(c2)
	t.Logf("chapter list after a restart (chapters.json loaded): first %v, then %v",
		list(c2, s2, 1).Round(time.Microsecond), list(c2, s2, 20).Round(time.Microsecond))
	s2.IgnoreChapterMeta = true
	t.Logf("chapter list, metadata ignored: %v", list(c2, s2, 20).Round(time.Microsecond))
}

// TestRealFirstStart: a first start with chapter metadata read, from a cold
// file cache: the scan (series metadata), then warmInfos (every chapter).
func TestRealFirstStart(t *testing.T) {
	if os.Getenv("SHELF_BENCH_SLOW") == "" {
		t.Skip("set SHELF_BENCH_SLOW=1: reads every chapter's metadata")
	}
	benchQuiet(t)
	pre, _ := realCatalog(t, true)
	for _, b := range allBooks(pre) {
		evictFile(t, b.Path)
	}
	c, d := realCatalog(t, false)
	t.Logf("first scan, metadata read, cold: %v", d.Round(time.Millisecond))
	start := time.Now()
	c.warmInfos()
	t.Logf("warmInfos: %v", time.Since(start).Round(time.Millisecond))
	if fi, err := os.Stat(c.cfg.infoFile); err == nil {
		t.Logf("chapters.json: %.2f MB for %d chapters", float64(fi.Size())/1e6, len(allBooks(c)))
	}
}

// ---- equivalence with the code before the changes ---------------------------

// oldNaturalCompare is naturalCompare before it stopped allocating.
func oldNaturalCompare(a, b string) int {
	la, lb := strings.ToLower(a), strings.ToLower(b)
	i, j := 0, 0
	for i < len(la) && j < len(lb) {
		ca, cb := la[i], lb[j]
		if isDigit(ca) && isDigit(cb) {
			si, sj := i, j
			for i < len(la) && isDigit(la[i]) {
				i++
			}
			for j < len(lb) && isDigit(lb[j]) {
				j++
			}
			na := strings.TrimLeft(la[si:i], "0")
			nb := strings.TrimLeft(lb[sj:j], "0")
			if len(na) != len(nb) {
				return len(na) - len(nb)
			}
			if c := strings.Compare(na, nb); c != 0 {
				return c
			}
			continue
		}
		if ca != cb {
			return int(ca) - int(cb)
		}
		i++
		j++
	}
	if c := (len(la) - i) - (len(lb) - j); c != 0 {
		return c
	}
	return strings.Compare(a, b)
}

func sign(n int) int { return min(max(n, -1), 1) }

// TestBenchNaturalCompareSame: same order as before, on random strings with
// case, digits, leading zeros, non-ASCII (Kelvin sign lowercases to ASCII k),
// invalid UTF-8 and U+FFFD.
func TestBenchNaturalCompareSame(t *testing.T) {
	needBench(t)
	parts := []string{"a", "A", "b", "B", "k", "K", "\u212a", "é", "É", "ß", "İ", "0", "00", "1", "2", "9", "10", "007",
		" ", "-", ".", "_", "\xff", "\xc3", "\ufffd", "Chapter ", "Vol.", "日本"}
	rng := rand.New(rand.NewPCG(1, 2))
	gen := func() string {
		var sb strings.Builder
		for n := rng.IntN(7); n > 0; n-- {
			sb.WriteString(parts[rng.IntN(len(parts))])
		}
		return sb.String()
	}
	for i := 0; i < 2_000_000; i++ {
		a, b := gen(), gen()
		if rng.IntN(4) == 0 {
			b = a + gen() // shared prefixes
		}
		if got, want := sign(naturalCompare(a, b)), sign(oldNaturalCompare(a, b)); got != want {
			t.Fatalf("naturalCompare(%q, %q) = %d, before %d", a, b, got, want)
		}
	}
}

// oldEvalCondition is evalCondition before conditions were compiled.
func oldEvalCondition(raw json.RawMessage, s *Series) bool {
	if len(raw) == 0 || string(raw) == "null" {
		return true
	}
	var node map[string]json.RawMessage
	if err := json.Unmarshal(raw, &node); err != nil {
		return true
	}
	for key, val := range node {
		switch key {
		case "allOf", "anyOf":
			var children []json.RawMessage
			if json.Unmarshal(val, &children) != nil || len(children) == 0 {
				continue
			}
			any := false
			for _, c := range children {
				ok := oldEvalCondition(c, s)
				if key == "allOf" && !ok {
					return false
				}
				any = any || ok
			}
			if key == "anyOf" && !any {
				return false
			}
		case "collectionId":
			return false
		case "libraryId", "genre", "tag", "publisher", "seriesStatus", "author":
			var op operator
			if json.Unmarshal(val, &op) != nil || (op.Operator != "is" && op.Operator != "isNot") {
				continue
			}
			if compileLeaf(key, op.Value)(s) != (op.Operator == "is") {
				return false
			}
		}
	}
	return true
}

// TestBenchConditionSame: compiled conditions match the same series as
// before, on random condition trees, including malformed parts.
func TestBenchConditionSame(t *testing.T) {
	needBench(t)
	series := synthSeries(300)
	series[0].Meta.Publisher, series[1].Meta.Status = "Marvel", "ENDED"
	rng := rand.New(rand.NewPCG(3, 4))
	leaves := []string{
		`{"libraryId":{"operator":"is","value":"lib1"}}`, `{"libraryId":{"operator":"isNot","value":"lib2"}}`,
		`{"genre":{"operator":"is","value":"drama"}}`, `{"genre":{"operator":"isNot","value":"Action"}}`,
		`{"tag":{"operator":"is","value":"TAG"}}`, `{"publisher":{"operator":"is","value":"marvel"}}`,
		`{"seriesStatus":{"operator":"is","value":"ended"}}`, `{"author":{"operator":"is","value":{"name":"writer 3","role":"writer"}}}`,
		`{"author":{"operator":"isNot","value":{"name":"Artist 5","role":"penciller"}}}`,
		`{"genre":{"operator":"is","value":7}}`, `{"genre":{"operator":"isNot","value":[1]}}`, `{"genre":{"operator":"beginsWith","value":"A"}}`,
		`{"genre":"x"}`, `{"deleted":{"operator":"isFalse"}}`, `{"readStatus":{"operator":"is","value":"READ"}}`,
		`{"collectionId":{"operator":"is","value":"c"}}`, `null`, `[]`, `{"allOf":[]}`, `{"anyOf":"x"}`,
		`{"genre":{"operator":"is","value":"Drama"},"libraryId":{"operator":"is","value":"lib0"}}`,
	}
	var gen func(depth int) string
	gen = func(depth int) string {
		if depth == 0 || rng.IntN(3) == 0 {
			return leaves[rng.IntN(len(leaves))]
		}
		kids := make([]string, rng.IntN(4))
		for i := range kids {
			kids[i] = gen(depth - 1)
		}
		key := []string{"allOf", "anyOf"}[rng.IntN(2)]
		return fmt.Sprintf(`{%q:[%s]}`, key, strings.Join(kids, ","))
	}
	for i := 0; i < 3000; i++ {
		raw := json.RawMessage(gen(4))
		f := compileCondition(raw)
		for _, s := range series {
			if got, want := f(s), oldEvalCondition(raw, s); got != want {
				t.Fatalf("condition %s on %q: %v, before %v", raw, s.Name, got, want)
			}
		}
	}
}

// TestReal7RarWholeChapter: reading all of a RAR chapter: unpacked first
// (as shelf did for every RAR), against in place, one page at a time and
// four at a time (readers fetch ahead); from a cold file cache, and warm
// (file in memory: decoding only, what a slow CPU feels).
func TestReal7RarWholeChapter(t *testing.T) {
	benchQuiet(t)
	c, _ := realCatalog(t, true)
	sample := spread(booksByExt(allBooks(c), ".cbr"), 12)
	// readAll reads every page of b in place with this many readers, and
	// returns the time to page 1 and to all of them.
	readAll := func(b *Book, workers int) (p1, all time.Duration, n int) {
		c.forgetPages(b)
		start := time.Now()
		if err := drain(c.openPage(b, 1)); err != nil { // lists the chapter
			t.Fatal(err)
		}
		p1 = time.Since(start)
		pages, err := c.pagesFor(b) // listed now
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		next := make(chan int)
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for p := range next {
					if err := drain(c.openPage(b, p)); err != nil {
						t.Error(err)
					}
				}
			}()
		}
		for p := 2; p <= len(pages); p++ {
			next <- p
		}
		close(next)
		wg.Wait()
		return p1, time.Since(start), len(pages)
	}
	cols := []string{"unpack p1", "unpack all", "place p1", "place all", "place x4", "warm x1", "warm x4"}
	got := map[string][]time.Duration{}
	t.Logf("%7s %6s %11s %11s %10s %10s %10s %10s %10s  %s", "MB", "pages", "unpack p1", "unpack all", "place p1", "place all", "place x4", "warm x1", "warm x4", "chapter")
	for i, b := range sample {
		fi, err := os.Stat(b.Path)
		if err != nil {
			t.Fatal(err)
		}
		row := map[string]time.Duration{}
		// Unpacked, as before: page 1 after the whole chapter is unpacked.
		evictFile(t, b.Path)
		rc := newRarCache(filepath.Join(t.TempDir(), fmt.Sprint(i)), 2048<<20)
		start := time.Now()
		pages, err := rc.pages(b, fi)
		if err != nil {
			t.Logf("skip %s: %v", b.Path, err)
			continue
		}
		for j, p := range pages {
			os.ReadFile(p.path)
			if j == 0 {
				row["unpack p1"] = time.Since(start)
			}
		}
		row["unpack all"] = time.Since(start)

		evictFile(t, b.Path)
		row["place p1"], row["place all"], _ = readAll(b, 1)
		evictFile(t, b.Path)
		_, row["place x4"], _ = readAll(b, 4)
		os.ReadFile(b.Path) // now in memory
		_, row["warm x1"], _ = readAll(b, 1)
		_, row["warm x4"], _ = readAll(b, 4)

		line := fmt.Sprintf("%7.1f %6d", float64(b.Size)/1e6, len(pages))
		for _, col := range cols {
			got[col] = append(got[col], row[col])
			line += fmt.Sprintf(" %*s", max(len(col), 10), msec(row[col]))
		}
		t.Logf("%s  %s", line, filepath.Base(b.Path))
	}
	summary := "median:"
	for _, col := range cols {
		summary += fmt.Sprintf(" %s %s ms;", col, msec(median(got[col])))
	}
	t.Log(summary)
}

// oldSortSeries is sortSeries before the index kept title order: a stable
// sort of the matched series, in scan order.
func oldSortSeries(list []*Series, sortParam string) {
	field, dir, _ := strings.Cut(sortParam, ",")
	desc := dir == "desc"
	var cmp func(a, b *Series) int
	switch field {
	case "createdDate":
		cmp = func(a, b *Series) int { return a.Created.Compare(b.Created) }
	case "lastModifiedDate":
		cmp = func(a, b *Series) int { return a.Modified.Compare(b.Modified) }
	default:
		cmp = func(a, b *Series) int { return naturalCompare(a.Meta.Title, b.Meta.Title) }
	}
	slices.SortStableFunc(list, func(a, b *Series) int {
		if desc {
			return cmp(b, a)
		}
		return cmp(a, b)
	})
}

// TestBenchSortSame checks series lists are sorted as before, ties included,
// for random libraries and filters. By title: from the title-ordered index,
// against the old sort of the scan order. By date: against the old stable
// sort of the same title-ordered list (series with the same date used to be
// in scan order).
func TestBenchSortSame(t *testing.T) {
	needBench(t)
	rng := rand.New(rand.NewPCG(5, 6))
	titles := []string{"Banana", "banana", "Chapter 2", "chapter 10", "X-Men", "x-men (2)", "Ä", "a", ""}
	day := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for trial := 0; trial < 3000; trial++ {
		scan := make([]*Series, 1+rng.IntN(60))
		for i := range scan {
			scan[i] = &Series{Name: fmt.Sprint(i), Meta: seriesMeta{Title: titles[rng.IntN(len(titles))]},
				Created: day.AddDate(0, 0, rng.IntN(5)), Modified: day.AddDate(0, 0, rng.IntN(5))}
		}
		keep := func(s *Series) bool { return len(s.Name)%2 == 0 || rng.IntN(3) > 0 }
		index := slices.Clone(scan)
		sortByTitle(index)
		for _, p := range []string{"metadata.titleSort,asc", "metadata.titleSort,desc", "", "relevance,asc",
			"createdDate,asc", "createdDate,desc", "lastModifiedDate,asc", "lastModifiedDate,desc"} {
			kept := map[*Series]bool{}
			for _, s := range scan {
				kept[s] = keep(s)
			}
			var old, got []*Series
			from := scan
			if strings.Contains(p, "Date") {
				from = index
			}
			for _, s := range from {
				if kept[s] {
					old = append(old, s)
				}
			}
			for _, s := range index {
				if kept[s] {
					got = append(got, s)
				}
			}
			oldSortSeries(old, p)
			sortSeries(got, p)
			if !slices.Equal(old, got) {
				t.Fatalf("trial %d, sort %q: differs", trial, p)
			}
		}
	}
}
