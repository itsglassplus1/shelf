package main

import (
	"bytes"
	"log"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A rescan that fails (a category gone: say, a drive unmounted) keeps the
// previous library, logs once, retries on every check, and recovers when the
// problem is fixed.
func TestRescanFailureKeepsLibrary(t *testing.T) {
	cat, _ := testLibrary(t)
	var logs bytes.Buffer
	log.SetOutput(&logs)
	before := cat.current()

	manga := filepath.Join(cat.cfg.root, "manga")
	if err := os.Rename(manga, manga+".away"); err != nil {
		t.Fatal(err)
	}
	cat.checkForChanges()
	cat.checkForChanges() // retried, not logged again
	if cat.current() != before {
		t.Error("failed rescan replaced the library")
	}
	if n := strings.Count(logs.String(), "rescan failed"); n != 1 || !strings.Contains(logs.String(), "category does not exist") {
		t.Errorf("log: %q; want one rescan failure naming the category", logs.String())
	}

	// Fixed, and a new series added meanwhile: picked up, recovery logged.
	if err := os.Rename(manga+".away", manga); err != nil {
		t.Fatal(err)
	}
	writeZip(t, filepath.Join(cat.cfg.root, "comics", "New", "c1.cbz"), "p.png", "x")
	touchLater(t, filepath.Join(cat.cfg.root, "comics"))
	cat.checkForChanges()
	if cat.current() == before || cat.lastError != "" || !strings.Contains(logs.String(), "problem resolved") {
		t.Errorf("not recovered: lastError %q, log %q", cat.lastError, logs.String())
	}
	if seriesNamed(cat, "New") == nil {
		t.Error("series added while the rescan was failing not picked up")
	}
}

// A series name collision skips only the newcomer: the rest of the library
// is updated.
func TestRescanCollisionSkipsOnlyThatSeries(t *testing.T) {
	cat, _ := testLibrary(t)
	var logs bytes.Buffer
	log.SetOutput(&logs)
	other := seriesNamed(cat, "Other") // in manga

	// "Other" now also in comics, which comes first; and a new series.
	dup := filepath.Join(cat.cfg.root, "comics", "Other")
	writeZip(t, filepath.Join(dup, "c1.cbz"), "p.png", "x")
	writeZip(t, filepath.Join(cat.cfg.root, "comics", "New", "c1.cbz"), "p.png", "x")
	touchLater(t, filepath.Join(cat.cfg.root, "comics"))
	cat.checkForChanges()
	cat.checkForChanges() // retried, not logged again
	if got := seriesNamed(cat, "Other"); got != other {
		t.Errorf("Other: %+v, want the series already in the library (%s)", got, other.Dir)
	}
	if seriesNamed(cat, "New") == nil {
		t.Error("new series not picked up beside the collision")
	}
	if n := strings.Count(logs.String(), "collision"); n != 1 || !strings.Contains(logs.String(), "skipping\n    "+dup) {
		t.Errorf("log: %q; want the collision once, skipping %s", logs.String(), dup)
	}

	os.RemoveAll(dup)
	touchLater(t, filepath.Join(cat.cfg.root, "comics"))
	cat.checkForChanges()
	if cat.lastError != "" || !strings.Contains(logs.String(), "problem resolved") {
		t.Errorf("not resolved: lastError %q, log %q", cat.lastError, logs.String())
	}
}

// A series folder that can't be read keeps its previous version, or is
// skipped if new; it is retried on every check and picked up once readable,
// though fixing it changes no mtime watched.
func TestRescanUnreadableSeries(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root reads any folder")
	}
	cat, _ := testLibrary(t)
	var logs bytes.Buffer
	log.SetOutput(&logs)
	zipSeries := seriesNamed(cat, "Zip Series")

	locked := []string{zipSeries.Dir, filepath.Join(cat.cfg.root, "comics", "Locked")}
	writeZip(t, filepath.Join(locked[1], "c1.cbz"), "p.png", "x")
	writeZip(t, filepath.Join(cat.cfg.root, "comics", "New", "c1.cbz"), "p.png", "x")
	for _, d := range locked {
		touchLater(t, d) // changed, so rescanned
		if err := os.Chmod(d, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Chmod(d, 0o755) })
	}
	touchLater(t, filepath.Join(cat.cfg.root, "comics"))
	cat.checkForChanges()
	cat.checkForChanges()
	if got := seriesNamed(cat, "Zip Series"); got != zipSeries {
		t.Error("unreadable series not kept as it was")
	}
	if seriesNamed(cat, "Locked") != nil || seriesNamed(cat, "New") == nil {
		t.Error("want the unreadable new series skipped and the readable one added")
	}
	if l := logs.String(); strings.Count(l, "could not be used") != 1 ||
		!strings.Contains(l, `series "Zip Series" kept as it was`) || !strings.Contains(l, `skipping series "Locked"`) {
		t.Errorf("log: %q; want both series named, once", l)
	}

	for _, d := range locked {
		os.Chmod(d, 0o755)
	}
	cat.checkForChanges()
	if seriesNamed(cat, "Locked") == nil || seriesNamed(cat, "Zip Series") == zipSeries || cat.lastError != "" {
		t.Errorf("not picked up once readable; lastError %q", cat.lastError)
	}
}

func seriesNamed(cat *Catalog, name string) *Series {
	for _, s := range cat.current().series {
		if s.Name == name {
			return s
		}
	}
	return nil
}

// touchLater moves a folder's mtime forward, so a change is seen even on
// file systems with coarse timestamps.
func touchLater(t *testing.T, p string) {
	t.Helper()
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(p, later, later); err != nil {
		t.Fatal(err)
	}
}

// A category's _oneshots folder (any case) is no series: each chapter in it
// is a series of its own, named after it, picked up and dropped on a
// rescan like any series, and served with Komga's oneshot flag.
func TestOneshots(t *testing.T) {
	var logs bytes.Buffer
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	root, data := t.TempDir(), t.TempDir()
	one := filepath.Join(root, "a", "_Oneshots")
	writeZip(t, filepath.Join(root, "a", "S", "c1.cbz"), "p.png", "s")
	writeZip(t, filepath.Join(one, "Alpha.cbz"), "p.png", "alpha", "ComicInfo.xml",
		`<ComicInfo><Series>Alpha Title</Series><Title>Oneshot</Title></ComicInfo>`)
	writeZip(t, filepath.Join(one, "Delta.cbz"), "p.png", "delta", "ComicInfo.xml",
		`<ComicInfo><ty:PublishingStatusTachiyomi xmlns:ty="x">Ongoing</ty:PublishingStatusTachiyomi></ComicInfo>`)
	writeZip(t, filepath.Join(one, ".hidden.cbz"), "p.png", "x")
	writeZip(t, filepath.Join(one, "Dup.cbz"), "p.png", "x")
	writeZip(t, filepath.Join(root, "b", "Dup", "c1.cbz"), "p.png", "x")
	os.MkdirAll(filepath.Join(one, "Gamma"), 0o755)
	os.WriteFile(filepath.Join(one, "Gamma", "p1.png"), []byte("gamma page"), 0o644)
	os.WriteFile(filepath.Join(one, "cover.jpg"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(one, "notes.txt"), []byte("x"), 0o644)

	cat := newCatalog(config{root: root, categories: []string{"a", "b"},
		cacheDir: filepath.Join(data, "cache"), seriesDir: filepath.Join(data, "series"), cacheMax: 1 << 20})
	if err := cat.refresh(); err != nil {
		t.Fatalf("scan failed: %v", err)
	}
	var names []string
	for _, s := range cat.current().series {
		names = append(names, s.Name)
	}
	if got := strings.Join(names, ","); got != "Alpha,Delta,Dup,Gamma,S" {
		t.Fatalf("series %s, want Alpha,Delta,Dup,Gamma,S (by title: Alpha Title first)", got)
	}
	if d := seriesNamed(cat, "Dup"); d.Oneshot != true { // _oneshots is in a, listed first
		t.Errorf("Dup: the folder in b served, want the oneshot in a")
	}
	if !strings.Contains(logs.String(), "collision") {
		t.Errorf("Dup collision not logged: %q", logs.String())
	}

	alpha := seriesNamed(cat, "Alpha")
	if !alpha.Oneshot || len(alpha.Books) != 1 || alpha.Books[0].Title != "Alpha" || alpha.Books[0].IsDir {
		t.Errorf("Alpha: %+v, want a oneshot with its one chapter", alpha)
	}
	if alpha.Meta.Title != "Alpha Title" || alpha.Meta.Status != "ENDED" {
		t.Errorf("Alpha: title %q status %q, want the ComicInfo series and ENDED", alpha.Meta.Title, alpha.Meta.Status)
	}
	if st := seriesNamed(cat, "Delta").Meta.Status; st != "ONGOING" {
		t.Errorf("Delta status %q, want the one in its ComicInfo", st)
	}
	if g := seriesNamed(cat, "Gamma"); !g.Oneshot || len(g.Books) != 1 || !g.Books[0].IsDir {
		t.Errorf("Gamma: %+v, want a oneshot of a folder of images", g)
	}
	if s := seriesNamed(cat, "S"); s.Oneshot || s.Meta.Status != "" {
		t.Errorf("S: oneshot %v status %q, want an ordinary series", s.Oneshot, s.Meta.Status)
	}

	// Served with the flag, and readable.
	srv := httptest.NewServer(newServer(cat, nil))
	t.Cleanup(srv.Close)
	all := seriesByName(t, srv.URL)
	if !all["Gamma"].Oneshot || all["Gamma"].BooksCount != 1 || all["S"].Oneshot {
		t.Errorf("series DTOs: Gamma %+v, S %+v", all["Gamma"], all["S"])
	}
	books := booksOf(t, srv.URL, all["Gamma"].ID)
	if len(books) != 1 || !books[0].Oneshot {
		t.Fatalf("Gamma books: %+v", books)
	}
	if code, got := fetch(t, "GET", srv.URL+"/api/v1/books/"+books[0].ID+"/pages/1", ""); code != 200 || got != "gamma page" {
		t.Errorf("Gamma page 1: %d %q", code, got)
	}

	// Collision resolved; then no change, no rescan.
	os.RemoveAll(filepath.Join(root, "b", "Dup"))
	touchLater(t, filepath.Join(root, "b"))
	cat.checkForChanges()
	if cat.lastError != "" {
		t.Fatalf("collision not resolved: %q", cat.lastError)
	}
	before := cat.current()
	cat.checkForChanges()
	if cat.current() != before {
		t.Error("rescan without changes")
	}

	// Added and removed inside _oneshots: only its mtime changes.
	writeZip(t, filepath.Join(one, "New.cbz"), "p.png", "x")
	touchLater(t, one)
	cat.checkForChanges()
	if seriesNamed(cat, "New") == nil {
		t.Error("oneshot added not picked up")
	}
	os.Remove(filepath.Join(one, "Alpha.cbz"))
	touchLater(t, one)
	cat.checkForChanges()
	if seriesNamed(cat, "Alpha") != nil {
		t.Error("oneshot removed not dropped")
	}
	if seriesNamed(cat, "Delta") != before.seriesByID[makeID("series", "Delta")] {
		t.Error("unchanged oneshot scanned again")
	}
}
