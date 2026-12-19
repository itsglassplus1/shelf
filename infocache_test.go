package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// infoCatalog returns a scanned catalog of one series with chapters 1 and 2,
// saving its metadata in data.
func infoCatalog(t *testing.T, root, data string) *Catalog {
	t.Helper()
	c := newCatalog(config{root: root, categories: []string{"c"},
		cacheDir: filepath.Join(data, "cache"), seriesDir: filepath.Join(data, "series"),
		infoFile: filepath.Join(data, "chapters.json"), cacheMax: 1 << 20})
	if err := c.refresh(); err != nil {
		t.Fatal(err)
	}
	return c
}

func infoLibrary(t *testing.T) (root, data, dir string) {
	t.Helper()
	root, data = t.TempDir(), t.TempDir()
	dir = filepath.Join(root, "c", "S")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"1", "2"} {
		writeZip(t, filepath.Join(dir, n+".cbz"), "p.jpg", "x",
			"ComicInfo.xml", "<ComicInfo><Title>Title "+n+"</Title><Writer>W</Writer></ComicInfo>")
	}
	return root, data, dir
}

// replaceKeepingStamp overwrites p with junk of the same size and mtime, so
// only a cached result can still give its metadata.
func replaceKeepingStamp(t *testing.T, p string) {
	t.Helper()
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, make([]byte, fi.Size()), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(p, fi.ModTime(), fi.ModTime()); err != nil {
		t.Fatal(err)
	}
}

func TestInfosSurviveRestart(t *testing.T) {
	defer func(d time.Duration) { infoSaveDelay = d }(infoSaveDelay)
	infoSaveDelay = 0
	root, data, dir := infoLibrary(t)
	infoCatalog(t, root, data).warmInfos()

	replaceKeepingStamp(t, filepath.Join(dir, "1.cbz"))
	writeZip(t, filepath.Join(dir, "2.cbz"), "ComicInfo.xml", "<ComicInfo><Title>Changed title</Title></ComicInfo>")

	c := infoCatalog(t, root, data)
	chs := c.chapters(c.current().series[0])
	if chs[0].title != "Title 1" || len(chs[0].info.Authors) != 1 || chs[0].info.Authors[0].Name != "W" {
		t.Errorf("unchanged chapter was not taken from the file: %q %+v", chs[0].title, chs[0].info)
	}
	if chs[1].title != "Changed title" {
		t.Errorf("changed chapter: %q", chs[1].title)
	}

	// Listing saved the changed chapter too, in the background.
	c.infos.pending.Wait()
	replaceKeepingStamp(t, filepath.Join(dir, "2.cbz"))
	c = infoCatalog(t, root, data)
	if got := c.chapters(c.current().series[0])[1].title; got != "Changed title" {
		t.Errorf("after listing and restarting: %q", got)
	}
}

func TestInfosUnusableFile(t *testing.T) {
	for name, content := range map[string]string{
		"broken":        "{",
		"other version": `{"version":-1,"chapters":{}}`,
		"null entries":  `{"version":1,"chapters":{"x":null}}`,
	} {
		root, data, _ := infoLibrary(t)
		if err := os.WriteFile(filepath.Join(data, "chapters.json"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		c := infoCatalog(t, root, data)
		if got := c.chapters(c.current().series[0])[0].title; got != "Title 1" {
			t.Errorf("%s: title %q", name, got)
		}
	}
}

func TestInfosFailureNotSaved(t *testing.T) {
	root, data, dir := infoLibrary(t)
	replaceKeepingStamp(t, filepath.Join(dir, "1.cbz"))
	c := infoCatalog(t, root, data)
	c.warmInfos()
	id := c.current().series[0].Books[0].ID
	if e := c.infos.m[id]; e == nil || !e.failed {
		t.Fatalf("failure not remembered: %+v", e)
	}
	if e := infoCatalog(t, root, data).infos.m[id]; e != nil {
		t.Errorf("failure was saved: %+v", e)
	}
}

// A failed save leaves the metadata to save, so the next save (or the one on
// stopping) writes it; the failure is logged once.
func TestInfosSaveRetriedAfterFailure(t *testing.T) {
	root, data, _ := infoLibrary(t)
	c := infoCatalog(t, root, data)
	var logs bytes.Buffer
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	// A folder where the file goes: the rename at the end of a save fails.
	if err := os.MkdirAll(filepath.Join(c.infos.file, "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	c.chapters(c.current().series[0]) // reads both chapters
	c.infos.save()
	c.infos.save()
	if n := strings.Count(logs.String(), "could not save"); n != 1 {
		t.Errorf("failure logged %d times, want 1: %q", n, logs.String())
	}

	os.RemoveAll(c.infos.file)
	c.infos.save()
	if !strings.Contains(logs.String(), "saved again") {
		t.Errorf("recovery not logged: %q", logs.String())
	}
	if got := len(infoCatalog(t, root, data).infos.m); got != 2 {
		t.Errorf("after a restart: %d chapters' metadata, want 2", got)
	}
}

// Requests for a chapter that is being read wait for that result.
func TestInfoReadOnce(t *testing.T) {
	root, data, dir := infoLibrary(t)
	c := infoCatalog(t, root, data)
	b := c.current().series[0].Books[0]

	unlock := c.infos.reading.lock(b.ID) // as if a read were under way
	got := make([]*chapterMeta, 5)
	var wg sync.WaitGroup
	for i := range got {
		wg.Add(1)
		go func() { defer wg.Done(); got[i] = c.chapterInfo(b) }()
	}
	time.Sleep(50 * time.Millisecond)
	want := &chapterMeta{Title: "from the first read"}
	mod, size := infoStamp(b)
	c.infos.mu.Lock()
	c.infos.m[b.ID] = &cachedInfo{ModTime: mod, Size: size, Info: want}
	c.infos.mu.Unlock()
	unlock()
	wg.Wait()
	for i, g := range got {
		if g != want {
			t.Errorf("request %d read %s again: %+v", i, dir, g)
		}
	}
}

// The background pass stands aside while a chapter list is being built.
func TestWarmInfosWaitsForListing(t *testing.T) {
	root, data, _ := infoLibrary(t)
	c := infoCatalog(t, root, data)
	before := len(c.infos.m) // the scan cached the latest chapter
	c.listing.Add(1)
	done := make(chan struct{})
	go func() { c.warmInfos(); close(done) }()
	time.Sleep(50 * time.Millisecond)
	c.infos.mu.Lock()
	n := len(c.infos.m)
	c.infos.mu.Unlock()
	if n != before {
		t.Errorf("read %d chapters during a listing", n-before)
	}
	c.listing.Add(-1)
	<-done
	if len(c.infos.m) != 2 {
		t.Errorf("cached %d chapters, want 2", len(c.infos.m))
	}
}

// A series without metadata asks the chapter cache whether its chapters have
// a ComicInfo.xml, instead of reading the archives on every start.
func TestSeriesWithoutMetaUsesCache(t *testing.T) {
	root, data := t.TempDir(), t.TempDir()
	dir := filepath.Join(root, "c", "S")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"1", "2"} {
		writeZip(t, filepath.Join(dir, n+".cbz"), "p.jpg", "x")
	}
	c := infoCatalog(t, root, data)
	c.warmInfos()

	// Junk now: reading it would log a warning.
	replaceKeepingStamp(t, filepath.Join(dir, "2.cbz"))
	var logs bytes.Buffer
	log.SetOutput(&logs)
	defer log.SetOutput(os.Stderr)
	c = infoCatalog(t, root, data)
	log.SetOutput(os.Stderr)

	if strings.Contains(logs.String(), "WARN") {
		t.Errorf("a chapter was read again:\n%s", logs.String())
	}
	s := c.current().series[0]
	if s.Meta.Title != "S" || s.Meta.Summary != "" {
		t.Errorf("meta = %+v, want none", s.Meta)
	}
	if _, err := os.Stat(filepath.Join(data, "series", "S", comicInfoName)); !os.IsNotExist(err) {
		t.Errorf("ComicInfo.xml copy made: %v", err)
	}
}

// A category in SHELF_IGNORE_CHAPTER_METADATA uses file names and takes no
// series metadata from its chapters; other categories are unaffected, and a
// series ComicInfo.xml placed by hand is still used.
func TestIgnoreChapterMetaCategory(t *testing.T) {
	root, data := t.TempDir(), t.TempDir()
	for _, dir := range []string{"comics/marvel/A", "comics/marvel/B", "manga/M"} {
		for _, n := range []string{"1", "2"} {
			writeZip(t, filepath.Join(root, dir, n+".cbz"), "p.jpg", "x",
				"ComicInfo.xml", "<ComicInfo><Title>Title "+n+"</Title><Number>9"+n+"</Number><Writer>W</Writer></ComicInfo>")
		}
	}
	if err := os.MkdirAll(filepath.Join(data, "series", "B"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(data, "series", "B", comicInfoName), []byte("<ComicInfo><Series>Mine</Series></ComicInfo>"), 0o644); err != nil {
		t.Fatal(err)
	}
	c := newCatalog(config{root: root, categories: []string{"comics/marvel", "manga"}, ignoreMeta: []string{"comics"},
		cacheDir: filepath.Join(data, "cache"), seriesDir: filepath.Join(data, "series"),
		infoFile: filepath.Join(data, "chapters.json"), cacheMax: 1 << 20})
	if err := c.refresh(); err != nil {
		t.Fatal(err)
	}
	c.warmInfos()

	byName := map[string]*Series{}
	for _, s := range c.current().series {
		byName[s.Name] = s
	}
	listing := func(s *Series) string {
		var out []string
		for _, ch := range c.chapters(s) {
			out = append(out, fmt.Sprintf("%s#%g", ch.title, ch.number))
		}
		return strings.Join(out, ",")
	}
	if got := listing(byName["A"]); got != "1#1,2#2" {
		t.Errorf("ignored category: chapters %q, want file names and numbers", got)
	}
	if a := byName["A"]; len(a.Meta.Authors) != 0 || fileExists(filepath.Join(data, "series", "A", comicInfoName)) {
		t.Errorf("ignored category: series metadata from a chapter (authors %v)", a.Meta.Authors)
	}
	if got := byName["B"].Meta.Title; got != "Mine" {
		t.Errorf("ignored category: series ComicInfo.xml placed by hand not used, title %q", got)
	}
	if got := listing(byName["M"]); got != "Title 1#91,Title 2#92" {
		t.Errorf("other category: chapters %q, want ComicInfo", got)
	}
	if m := byName["M"]; len(m.Meta.Authors) == 0 {
		t.Errorf("other category: no series metadata from its latest chapter")
	}
	for _, s := range []*Series{byName["A"], byName["B"]} {
		for _, b := range s.Books {
			if c.infos.m[b.ID] != nil {
				t.Errorf("ignored category: chapter %s read", b.Path)
			}
		}
	}

	// Only series of other categories are listed in the log.
	var buf bytes.Buffer
	log.SetOutput(&buf)
	c.logChapterMetaUse()
	log.SetOutput(os.Stderr)
	if got := buf.String(); !strings.Contains(got, "1 series take chapter titles") || !strings.Contains(got, "\n    M") {
		t.Errorf("log:\n%s", got)
	}
}

// walkLibrary makes series S in category c with chapters 1-3 (cbz): 1 and 2
// carry series info, 3 (the newest) none, as when a chapter from elsewhere
// is added to a downloaded series.
func walkLibrary(t *testing.T) (root, data, dir string) {
	t.Helper()
	root, data = t.TempDir(), t.TempDir()
	dir = filepath.Join(root, "c", "S")
	for _, n := range []string{"1", "2"} {
		writeZip(t, filepath.Join(dir, n+".cbz"), "p.jpg", "x",
			"ComicInfo.xml", "<ComicInfo><Series>Real "+n+"</Series><Summary>From "+n+"</Summary></ComicInfo>")
	}
	writeZip(t, filepath.Join(dir, "3.cbz"), "p.jpg", "x")
	return root, data, dir
}

// Series metadata comes from the newest chapter that has a ComicInfo.xml,
// not only the newest chapter.
func TestSeriesMetaWalksBackToNewestWithInfo(t *testing.T) {
	root, data, _ := walkLibrary(t)
	c := infoCatalog(t, root, data)
	s := c.current().series[0]
	if s.Meta.Title != "Real 2" || s.Meta.Summary != "From 2" {
		t.Errorf("meta = %+v, want chapter 2's", s.Meta)
	}
	copied, err := os.ReadFile(filepath.Join(data, "series", "S", comicInfoName))
	if err != nil || !strings.Contains(string(copied), "Real 2") {
		t.Errorf("copy: %q, %v", copied, err)
	}
}

// A ComicInfo.xml in an older chapter wins over a newer EPUB's author and
// description, which are used only when no chapter has a ComicInfo.xml.
func TestSeriesMetaPrefersComicInfoOverEpub(t *testing.T) {
	root, data, dir := walkLibrary(t)
	writeEpub(t, filepath.Join(dir, "4.epub"))
	s := infoCatalog(t, root, data).current().series[0]
	if s.Meta.Title != "Real 2" {
		t.Errorf("meta = %+v, want chapter 2's ComicInfo", s.Meta)
	}
}

// A chapters.json saved with every chapter's whole ComicInfo (before only
// the chapter fields were kept) loads as is, and is saved without the
// series fields.
func TestInfosOldFileLoads(t *testing.T) {
	root, data, dir := infoLibrary(t)
	c := infoCatalog(t, root, data)
	type oldEntry struct {
		ModTime time.Time  `json:"modTime"`
		Size    int64      `json:"size"`
		Info    *comicInfo `json:"info"`
	}
	chapters := map[string]oldEntry{}
	for i, b := range c.current().series[0].Books {
		mod, size := infoStamp(b)
		chapters[b.ID] = oldEntry{mod, size, &comicInfo{
			Title: fmt.Sprint("Old ", i+1), Number: fmt.Sprint(i + 7), Series: "Series", Summary: "A summary",
			Genres: []string{"Drama"}, Tags: []string{}, Translators: []string{"Scans"}, ReleaseDate: "2020-01-02",
			Authors: []authorDTO{{Name: "W", Role: "writer"}},
		}}
	}
	data1, err := json.Marshal(map[string]any{"version": infoVersion, "chapters": chapters})
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(data, "chapters.json")
	if err := os.WriteFile(file, data1, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"1", "2"} {
		replaceKeepingStamp(t, filepath.Join(dir, n+".cbz")) // only the file can tell now
	}

	c = infoCatalog(t, root, data)
	chs := c.chapters(c.current().series[0])
	for i, ch := range chs {
		want := chapterMeta{Title: fmt.Sprint("Old ", i+1), Number: fmt.Sprint(i + 7), Translators: []string{"Scans"},
			ReleaseDate: "2020-01-02", Authors: []authorDTO{{Name: "W", Role: "writer"}}}
		if ch.info == nil || !reflect.DeepEqual(*ch.info, want) {
			t.Errorf("chapter %d: %+v, want %+v", i+1, ch.info, want)
		}
	}
	c.infos.mu.Lock()
	c.infos.dirty = true
	c.infos.mu.Unlock()
	c.infos.save()
	saved, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if s := string(saved); strings.Contains(s, "Summary") || strings.Contains(s, "Drama") || !strings.Contains(s, "Old 1") {
		t.Errorf("saved: %s", s)
	}
}

// With copies disabled (data folder unusable), a series takes all of its
// metadata from the newest chapter's ComicInfo.xml, though chapters.json
// keeps only the chapter fields.
func TestSeriesMetaFromChapterWithoutCopies(t *testing.T) {
	root, data := t.TempDir(), t.TempDir()
	dir := filepath.Join(root, "c", "S")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeZip(t, filepath.Join(dir, "1.cbz"), "p.jpg", "x")
	writeZip(t, filepath.Join(dir, "2.cbz"), "p.jpg", "x", "ComicInfo.xml",
		"<ComicInfo><Title>T</Title><Series>Real</Series><Summary>Sum</Summary><Genre>Drama</Genre><Writer>W</Writer></ComicInfo>")
	c := newCatalog(config{root: root, categories: []string{"c"}, cacheDir: filepath.Join(data, "cache"),
		seriesDir: filepath.Join(data, "series"), infoFile: filepath.Join(data, "chapters.json"), cacheMax: 1 << 20})
	c.seriesRoot = "" // copies disabled
	if err := c.refresh(); err != nil {
		t.Fatal(err)
	}
	m := c.current().series[0].Meta
	if m.Title != "Real" || m.Summary != "Sum" || !slices.Equal(m.Genres, []string{"Drama"}) || len(m.Authors) != 1 {
		t.Errorf("meta = %+v", m)
	}
}

func TestChapterListKeptUntilMetaChanges(t *testing.T) {
	root, data, dir := infoLibrary(t)
	c := infoCatalog(t, root, data)
	s := c.current().series[0]
	titles := func() []string {
		var out []string
		for _, ch := range c.chapters(s) {
			out = append(out, ch.title)
		}
		return out
	}

	first := c.chapters(s)
	first[0].title = "changed by a caller" // must not reach the kept list
	if got, want := titles(), []string{"Title 1", "Title 2"}; !slices.Equal(got, want) {
		t.Fatalf("second list: %q, want %q", got, want)
	}
	if last := s.lastChapters.Load(); last == nil {
		t.Fatal("list not kept")
	}

	p := filepath.Join(dir, "2.cbz")
	writeZip(t, p, "p.jpg", "x", "ComicInfo.xml", "<ComicInfo><Title>New</Title></ComicInfo>")
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(p, later, later); err != nil {
		t.Fatal(err)
	}
	if got, want := titles(), []string{"Title 1", "New"}; !slices.Equal(got, want) {
		t.Fatalf("after a chapter changed: %q, want %q", got, want)
	}
}
