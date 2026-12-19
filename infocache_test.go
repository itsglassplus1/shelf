package main

import (
	"bytes"
	"log"
	"os"
	"path/filepath"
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

	// Listing saved the changed chapter too.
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

// Requests for a chapter that is being read wait for that result.
func TestInfoReadOnce(t *testing.T) {
	root, data, dir := infoLibrary(t)
	c := infoCatalog(t, root, data)
	b := c.current().series[0].Books[0]

	unlock := c.infos.reading.lock(b.ID) // as if a read were under way
	got := make([]*comicInfo, 5)
	var wg sync.WaitGroup
	for i := range got {
		wg.Add(1)
		go func() { defer wg.Done(); got[i] = c.chapterInfo(b) }()
	}
	time.Sleep(50 * time.Millisecond)
	want := &comicInfo{Title: "from the first read"}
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

// A series without metadata asks the chapter cache whether its latest chapter
// has a ComicInfo.xml, instead of reading the archive on every start.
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
		t.Errorf("latest chapter was read again:\n%s", logs.String())
	}
	s := c.current().series[0]
	if s.Meta.Title != "S" || s.Meta.Summary != "" {
		t.Errorf("meta = %+v, want none", s.Meta)
	}
	if _, err := os.Stat(filepath.Join(data, "series", "S", comicInfoName)); !os.IsNotExist(err) {
		t.Errorf("ComicInfo.xml copy made: %v", err)
	}
}

func chapterTitles(c *Catalog) string {
	var titles []string
	for _, ch := range c.chapters(c.current().series[0]) {
		titles = append(titles, ch.title)
	}
	return strings.Join(titles, ",")
}

// An ignore-chapter-metadata file, in the data folder or the library, makes
// a series use file names and no series metadata from its chapters. Adding or
// removing it is noticed while running, like any other change.
func TestIgnoreChapterMetaMarker(t *testing.T) {
	root, data, dir := infoLibrary(t)
	c := infoCatalog(t, root, data)
	if got := chapterTitles(c); got != "Title 1,Title 2" {
		t.Fatalf("titles = %q before marker", got)
	}
	touch := func(p string) {
		t.Helper()
		if err := os.WriteFile(p, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	copyDir := filepath.Join(data, "series", "S")
	copyPath := filepath.Join(copyDir, comicInfoName)

	// In the data folder: nothing else changes, so only the marker can
	// cause the rescan. The copy made before stays in use (documented).
	dataMarker := filepath.Join(copyDir, ignoreChapterMetaName)
	touch(dataMarker)
	c.checkForChanges()
	if got := chapterTitles(c); got != "1,2" {
		t.Errorf("data folder marker: titles = %q, want file names", got)
	}
	os.Remove(dataMarker)
	c.checkForChanges()
	if got := chapterTitles(c); got != "Title 1,Title 2" {
		t.Errorf("data folder marker removed: titles = %q", got)
	}

	// In the library, without a copy: no series metadata from the chapters.
	os.Remove(copyPath)
	libMarker := filepath.Join(dir, ignoreChapterMetaName)
	touch(libMarker)
	c.checkForChanges()
	s := c.current().series[0]
	if got := chapterTitles(c); got != "1,2" {
		t.Errorf("library marker: titles = %q, want file names", got)
	}
	if len(s.Meta.Authors) != 0 || fileExists(copyPath) {
		t.Errorf("library marker: series metadata taken from a chapter (authors %v, copy made: %v)",
			s.Meta.Authors, fileExists(copyPath))
	}
	os.Remove(libMarker)
	c.checkForChanges()
	if got := chapterTitles(c); got != "Title 1,Title 2" {
		t.Errorf("library marker removed: titles = %q", got)
	}
}

func TestLogChapterMetaUse(t *testing.T) {
	root, data, _ := infoLibrary(t)
	c := infoCatalog(t, root, data)
	c.warmInfos()
	logged := func() string {
		t.Helper()
		if err := c.refresh(); err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		log.SetOutput(&buf)
		defer log.SetOutput(os.Stderr)
		c.logChapterMetaUse()
		return buf.String()
	}

	if got := logged(); !strings.Contains(got, "1 series take chapter titles") || !strings.Contains(got, "\n    S") {
		t.Errorf("unmarked series not listed:\n%s", got)
	}

	// Marked, but the copy made before the marker is still there.
	copyDir := filepath.Join(data, "series", "S")
	if err := os.WriteFile(filepath.Join(copyDir, ignoreChapterMetaName), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	got := logged()
	if strings.Contains(got, "take chapter titles") || !strings.Contains(got, "copied from a chapter") {
		t.Errorf("marked series with a copy:\n%s", got)
	}

	// A ComicInfo.xml placed by hand is no reason to log.
	if err := os.WriteFile(filepath.Join(copyDir, comicInfoName), []byte("<ComicInfo><Series>Mine</Series></ComicInfo>"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := logged(); got != "" {
		t.Errorf("logged for a hand-placed ComicInfo.xml:\n%s", got)
	}
}
