package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/base32"
	"errors"
	"fmt"
	"log"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"
)

// While shelf is in use, a background loop checks every recheckInterval for
// new or removed series and chapters, so requests never wait for it. After
// idleAfter without requests the loop stops, leaving the disk alone (a slow
// HDD can spin down); the next browse request then checks once before
// answering and starts the loop again.
const (
	recheckInterval = 5 * time.Second
	idleAfter       = 10 * time.Minute
)

// Library is a category; Name is its folder relative to the library root.
type Library struct {
	ID, Name, Path string
}

// Series is a folder directly inside a category, or a oneshot: a chapter in
// a category's _oneshots folder, served as a series of its own. Its ID
// derives from the folder name alone (a oneshot's: its name without the
// extension): moving it to another category keeps it, renaming the folder
// makes a new series to clients.
type Series struct {
	ID, Name, Dir, LibraryID string
	Cover                    string    // path to cover.<ext> in the series folder, or ""
	DirMtime                 time.Time // series folder mtime when scanned
	Created                  time.Time // oldest chapter mtime (folder mtime without chapters)
	Modified                 time.Time // newest of folder and chapter mtimes; what Latest sorts by
	Books                    []*Book   // natural filename order; Number = position (1-based)

	Meta       seriesMeta
	MetaSrc    string    // file the metadata came from, or the copy path to watch ("" if none)
	MetaMtime  time.Time // its mtime when read (zero: it didn't exist)
	metaCopied bool      // a ComicInfo.xml copy was made during this scan

	// IgnoreChapterMeta: the series' category is in
	// SHELF_IGNORE_CHAPTER_METADATA, for collections whose file names are
	// kept right and embedded metadata isn't. Metadata inside chapter files
	// (ComicInfo.xml, EPUB) is then used for nothing, neither chapters nor
	// the series, like Komga's per-library importComicInfoBook and
	// importComicInfoSeries both off. A series ComicInfo.xml is still used.
	IgnoreChapterMeta bool

	// Oneshot: Dir is the chapter itself (an archive or a folder of
	// images), DirMtime its mtime, and Books that one chapter.
	Oneshot bool

	lastChapters atomic.Pointer[chapterList] // see Catalog.chapters
}

// seriesMeta is what the API reports about a series. Title is the ComicInfo
// <Series> if present, else the folder name; IDs always use the folder name.
type seriesMeta struct {
	Title, Summary, Status, Publisher string
	PublishingFinished                bool // see comicInfo
	Genres, Tags                      []string
	Authors                           []authorDTO
}

// Book is a chapter: an archive or folder in a series folder. Its ID derives
// from the series folder name and its own name, so renaming either makes a
// new chapter to clients.
type Book struct {
	ID, Title, Path string // Title: the name without extension; ComicInfo may override it (see chapter)
	IsDir           bool
	Size            int64 // archive size, or the total size of a folder's images
	Modified        time.Time
	Number          int
	Series          *Series
}

// index is the result of one complete scan. A rescan builds a new one and
// swaps it in whole, so a request sees one consistent library throughout.
type index struct {
	libs       []*Library
	series     []*Series // in title order (see sortByTitle)
	seriesByID map[string]*Series
	booksByID  map[string]*Book
	catMtimes  map[string]time.Time // category dir -> mtime when scanned
}

type Catalog struct {
	cfg config

	mu  sync.RWMutex
	idx *index

	refreshMu sync.Mutex
	lastError string // last logged rescan error, to avoid repeating it

	lastRequest atomic.Int64 // UnixNano of the latest request
	watchMu     sync.Mutex
	watching    bool // the background check loop is running

	pages      pageCache
	zips       zipCache
	infos      infoCache
	listing    atomic.Int32 // chapter lists being built; warmInfos waits for them
	notes      seriesLog    // once-per-change chapter numbering/title notes
	rar        *rarCache    // nil if the cache dir is unusable
	seriesRoot string       // <data>/series, "" if unusable
	covers     keyedMutex   // one cover copy made per series at a time
}

func newCatalog(cfg config) *Catalog {
	c := &Catalog{
		cfg:        cfg,
		pages:      pageCache{m: map[string]*bookPages{}},
		infos:      infoCache{file: cfg.infoFile, m: map[string]*cachedInfo{}},
		rar:        newRarCache(cfg.cacheDir, cfg.cacheMax),
		seriesRoot: newSeriesRoot(cfg.seriesDir),
	}
	c.infos.load()
	return c
}

func (c *Catalog) current() *index {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.idx
}

// makeID derives a stable, URL-safe ID from its parts.
func makeID(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		h.Write([]byte(p))
		h.Write([]byte{0})
	}
	return base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(h.Sum(nil)[:10])
}

// noteRequest records activity. For browse requests (libraries, series lists
// and details, chapter lists, filter values; not pages) it also makes sure the
// library is being watched: if the background loop is stopped (startup, or
// idle), it checks for changes before returning, so the answer is current,
// and starts the loop.
func (c *Catalog) noteRequest(browse bool) {
	c.lastRequest.Store(time.Now().UnixNano())
	if !browse {
		return
	}
	c.watchMu.Lock()
	if c.watching {
		c.watchMu.Unlock()
		return
	}
	c.watching = true
	c.watchMu.Unlock()
	c.checkForChanges()
	go c.watch()
}

// watch checks for changes every recheckInterval until shelf has been idle
// for idleAfter. It also closes archives that are no longer being read.
func (c *Catalog) watch() {
	t := time.NewTicker(recheckInterval)
	defer t.Stop()
	for range t.C {
		c.zips.closeIdle(false)
		idle := func() bool { return time.Since(time.Unix(0, c.lastRequest.Load())) > idleAfter }
		if idle() {
			c.watchMu.Lock()
			if idle() { // re-checked under the lock: a request may have just arrived
				c.watching = false
				c.watchMu.Unlock()
				c.zips.closeIdle(true)
				return
			}
			c.watchMu.Unlock()
		}
		c.checkForChanges()
	}
}

// checkForChanges rescans when a category or series folder changed since the
// last scan. A failed rescan (e.g. a missing category) is logged and the
// previous index stays in use; series that could not be used are logged and
// the rest of the library is updated (see refreshLocked).
func (c *Catalog) checkForChanges() {
	c.refreshMu.Lock()
	defer c.refreshMu.Unlock()
	if !c.changed() && c.lastError == "" {
		return
	}
	// While a problem is outstanding, retry on every check: fixing it (say,
	// a folder's permissions) needn't change any mtime watched.
	skipped, err := c.refreshLocked()
	if err != nil {
		c.noteProblem("ERROR: rescan failed, keeping previous library state:\n" + err.Error())
		return
	}
	c.noteSkipped(skipped)
}

// noteSkipped logs the series a scan could not use, or that the problem is
// resolved (see noteProblem).
func (c *Catalog) noteSkipped(skipped error) {
	msg := ""
	if skipped != nil {
		msg = "ERROR: some series folders could not be used; the rest of the library is up to date:\n" + skipped.Error()
	}
	c.noteProblem(msg)
}

// noteProblem logs msg if it differs from the last problem logged, or that
// the problem is resolved if msg is "". Called with refreshMu held.
func (c *Catalog) noteProblem(msg string) {
	if msg == c.lastError {
		return
	}
	if msg != "" {
		log.Print(msg)
	} else {
		log.Printf("rescan: problem resolved, library updated")
	}
	c.lastError = msg
}

func (c *Catalog) changed() bool {
	idx := c.current()
	differs := func(p string, mt time.Time) bool {
		fi, err := os.Stat(p)
		return err != nil || !fi.ModTime().Equal(mt)
	}
	for p, mt := range idx.catMtimes {
		if differs(p, mt) {
			return true
		}
	}
	for _, s := range idx.series {
		if differs(s.Dir, s.DirMtime) || !s.metaUnchanged() {
			return true
		}
	}
	return false
}

// metaUnchanged reports whether the file the series metadata came from (or
// the copy path being watched) is unchanged: not edited, deleted or created.
// Edits don't change the series folder's mtime, so they are checked here.
func (s *Series) metaUnchanged() bool {
	if s.MetaSrc == "" {
		return true
	}
	fi, err := os.Stat(s.MetaSrc)
	if err != nil {
		return s.MetaMtime.IsZero() // still absent
	}
	return !s.MetaMtime.IsZero() && fi.ModTime().Equal(s.MetaMtime)
}

// refresh scans the library (see refreshLocked). It returns an error, and
// changes nothing, only for a problem with the categories; series that
// could not be used are logged.
func (c *Catalog) refresh() error {
	c.refreshMu.Lock()
	defer c.refreshMu.Unlock()
	skipped, err := c.refreshLocked()
	if err == nil {
		c.noteSkipped(skipped)
	}
	return err
}

// refreshLocked builds a new index and swaps it in. Series whose folder is
// unchanged are reused without rescanning.
//
// A problem with the categories (missing, unreadable, listed twice, nested)
// returns err and keeps the previous index whole: with a drive unmounted,
// say, clients would otherwise see every series in it deleted. A problem
// with a series doesn't hold up the rest, and is returned in skipped:
//   - a series folder that can't be read keeps its previous version, if any;
//   - of series sharing a name (IDs derive from it), the one already in the
//     library is kept, else the first in category order.
func (c *Catalog) refreshLocked() (skipped, err error) {
	var errs, skips []error
	old := c.current()
	prev := map[string]*Series{}
	if old != nil {
		for _, s := range old.series {
			prev[s.Dir] = s
		}
	}

	idx := &index{
		seriesByID: map[string]*Series{},
		booksByID:  map[string]*Book{},
		catMtimes:  map[string]time.Time{},
	}

	// Validate categories: present, not duplicated, not nested.
	for i, a := range c.cfg.categories {
		for _, b := range c.cfg.categories[i+1:] {
			if a == b {
				errs = append(errs, fmt.Errorf("category listed twice: %s", a))
			} else if strings.HasPrefix(b+"/", a+"/") || strings.HasPrefix(a+"/", b+"/") {
				errs = append(errs, fmt.Errorf("categories are nested: %s <-> %s", a, b))
			}
		}
		if strings.Contains("/"+a+"/", "/../") {
			errs = append(errs, fmt.Errorf("category must not contain '..': %s", a))
		}
	}

	// The series folders of every category, before any is scanned, so a
	// name collision is settled the same way whichever category it is in.
	type folder struct {
		name, dir  string
		lib        *Library
		ignoreMeta bool
		oneshot    bool // dir is a chapter in the category's _oneshots folder
	}
	var folders []folder
	for _, cat := range c.cfg.categories {
		dir := filepath.Join(c.cfg.root, cat)
		ignoreMeta := c.cfg.chapterMetaIgnored(cat)
		fi, err := os.Stat(dir)
		if err != nil || !fi.IsDir() {
			errs = append(errs, fmt.Errorf("category does not exist or is not a directory: %s", dir))
			continue
		}
		idx.catMtimes[dir] = fi.ModTime()
		lib := &Library{ID: makeID("library", cat), Name: cat, Path: dir}
		idx.libs = append(idx.libs, lib)

		entries, err := os.ReadDir(dir)
		if err != nil {
			errs = append(errs, fmt.Errorf("reading %s: %w", dir, err))
			continue
		}
		for _, e := range entries {
			name := e.Name()
			if ignoredName(name) || !isDirEntryDir(dir, e) {
				continue // loose files in a category are ignored
			}
			if !strings.EqualFold(name, oneshotsFolder) {
				folders = append(folders, folder{name, filepath.Join(dir, name), lib, ignoreMeta, false})
				continue
			}
			// Its chapters are series of their own. Unreadable: an error
			// like an unreadable category, so its oneshots don't vanish.
			odir := filepath.Join(dir, name)
			ofi, err := os.Stat(odir)
			var oentries []os.DirEntry
			if err == nil {
				oentries, err = os.ReadDir(odir)
			}
			if err != nil {
				errs = append(errs, fmt.Errorf("reading %s: %w", odir, err))
				continue
			}
			idx.catMtimes[odir] = ofi.ModTime() // chapters added or removed
			for _, oe := range oentries {
				oname := oe.Name()
				if ignoredName(oname) {
					continue
				}
				if isDirEntryDir(odir, oe) {
					folders = append(folders, folder{oname, filepath.Join(odir, oname), lib, ignoreMeta, true})
				} else if ext := path.Ext(oname); chapterExts[strings.ToLower(ext)] {
					folders = append(folders, folder{strings.TrimSuffix(oname, ext), filepath.Join(odir, oname), lib, ignoreMeta, true})
				}
			}
		}
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}

	// Settle name collisions: keep the series already in the library, else
	// the first.
	dirs := map[string][]string{} // series name -> its folders, in order
	for _, f := range folders {
		dirs[f.name] = append(dirs[f.name], f.dir)
	}
	keep := map[string]string{} // series name -> the folder used
	for _, f := range folders { // in order, so the log message is the same every time
		name, ds := f.name, dirs[f.name]
		if _, done := keep[name]; done {
			continue
		}
		keep[name] = ds[0]
		for _, d := range ds {
			if prev[d] != nil {
				keep[name] = d
				break
			}
		}
		if len(ds) > 1 {
			var others []string
			for _, d := range ds {
				if d != keep[name] {
					others = append(others, "    "+d)
				}
			}
			skips = append(skips, fmt.Errorf("series name collision for %q (names must be unique across categories): serving\n    %s\n  and skipping\n%s",
				name, keep[name], strings.Join(others, "\n")))
		}
	}

	copied := 0 // ComicInfo.xml copies made during this scan
	for _, f := range folders {
		if keep[f.name] != f.dir {
			continue
		}
		p := prev[f.dir] // same folder, so same category
		var s *Series
		sfi, err := os.Stat(f.dir)
		switch {
		case err != nil:
		case p != nil && p.DirMtime.Equal(sfi.ModTime()) && p.metaUnchanged():
			s = p // unchanged: reuse
		case f.oneshot:
			s, err = scanOneshot(f.dir, f.name, f.lib.ID, sfi, f.ignoreMeta, c.seriesRoot, c.chapterInfo)
		default:
			s, err = scanSeries(f.dir, f.name, f.lib.ID, sfi.ModTime(), f.ignoreMeta, c.seriesRoot, c.chapterInfo)
		}
		if err != nil {
			if p == nil {
				skips = append(skips, fmt.Errorf("skipping series %q: %w", f.name, err))
				continue
			}
			skips = append(skips, fmt.Errorf("series %q kept as it was: %w", f.name, err))
			s = p
		}
		if s.metaCopied {
			copied++
			s.metaCopied = false
		}
		idx.series = append(idx.series, s)
		idx.seriesByID[s.ID] = s
		for _, b := range s.Books {
			idx.booksByID[b.ID] = b
		}
	}

	if copied > 0 {
		log.Printf("series: copied ComicInfo.xml from a chapter for %d series", copied)
	}
	sortByTitle(idx.series)
	c.mu.Lock()
	c.idx = idx
	c.mu.Unlock()
	c.pruneInfos(idx.booksByID)
	return errors.Join(skips...), nil
}

// systemFolders are folders NAS systems and filesystems put in shared
// folders: Synology's thumbnail cache and recycle bin, QNAP's recycle bin
// (the three Komga skips by default), and filesystem-root folders. Matched
// ignoring case.
var systemFolders = map[string]bool{
	"@eadir": true, "#recycle": true, "@recycle": true,
	"lost+found": true, "$recycle.bin": true, "system volume information": true,
}

// ignoredName reports whether a file or folder in a category or series is
// skipped: hidden (starting with "."), or a system folder.
func ignoredName(name string) bool {
	return strings.HasPrefix(name, ".") || systemFolders[strings.ToLower(name)]
}

// isDirEntryDir reports whether e is a directory, following symlinks.
func isDirEntryDir(parent string, e os.DirEntry) bool {
	if e.IsDir() {
		return true
	}
	if e.Type()&os.ModeSymlink != 0 {
		fi, err := os.Stat(filepath.Join(parent, e.Name()))
		return err == nil && fi.IsDir()
	}
	return false
}

// chapterExts are the archive extensions taken as chapters. The actual
// format is detected from the file's content when it's opened.
var chapterExts = map[string]bool{
	".cbz": true, ".zip": true, ".cbr": true, ".rar": true, ".cbt": true, ".tar": true, ".epub": true,
}

// scanSeries reads one series folder: sub-folders and chapterExts archives are
// its chapters, the first cover.* its cover, and ComicInfo.xml its metadata
// (see loadMeta). Anything else in the folder is ignored.
func scanSeries(dir, name, libID string, mtime time.Time, ignoreMeta bool, seriesRoot string, chapterInfo func(*Book) *chapterMeta) (*Series, error) {
	s := &Series{
		ID: makeID("series", name), Name: name, Dir: dir, LibraryID: libID,
		DirMtime: mtime, Created: mtime, Modified: mtime, IgnoreChapterMeta: ignoreMeta,
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", dir, err)
	}
	for _, e := range entries {
		fname := e.Name()
		if ignoredName(fname) {
			continue
		}
		p := filepath.Join(dir, fname)
		fi, err := os.Stat(p) // follows symlinks
		if err != nil {
			log.Printf("WARN: series %q: skipping unreadable entry: %v", name, err)
			continue
		}
		switch b := newBook(p, fi); {
		case b != nil:
			s.Books = append(s.Books, b)
		case s.Cover == "" && coverMediaType(p, fname) != "": // the first, in name order
			s.Cover = p
		case strings.EqualFold(fname, comicInfoName):
			s.MetaSrc = p // series-level ComicInfo.xml
		}
	}

	slices.SortFunc(s.Books, func(a, b *Book) int { return naturalCompare(filepath.Base(a.Path), filepath.Base(b.Path)) })
	s.finish(seriesRoot, chapterInfo)
	return s, nil
}

// oneshotsFolder is the folder, directly inside a category and matched
// ignoring case, whose chapters are each a series of their own, like
// Komga's oneshots directory.
const oneshotsFolder = "_oneshots"

// scanOneshot makes the series for a chapter in a _oneshots folder: named
// after the chapter, with that chapter only. Its metadata is found as for
// any series (see loadMeta), minus a ComicInfo.xml beside it; a oneshot
// whose metadata gives no status is reported as ended, as Komga does.
func scanOneshot(p, name, libID string, fi os.FileInfo, ignoreMeta bool, seriesRoot string, chapterInfo func(*Book) *chapterMeta) (*Series, error) {
	b := newBook(p, fi)
	if b == nil { // replaced since the folder was listed
		return nil, fmt.Errorf("not a chapter: %s", p)
	}
	s := &Series{
		ID: makeID("series", name), Name: name, Dir: p, LibraryID: libID,
		DirMtime: fi.ModTime(), Created: fi.ModTime(), Modified: fi.ModTime(),
		IgnoreChapterMeta: ignoreMeta, Oneshot: true,
		Books: []*Book{b},
	}
	s.finish(seriesRoot, chapterInfo)
	if s.Meta.Status == "" {
		s.Meta.Status = "ENDED"
	}
	return s, nil
}

// newBook returns the chapter at p if it is one: a folder, or an archive
// with one of chapterExts. Else nil.
func newBook(p string, fi os.FileInfo) *Book {
	fname := filepath.Base(p)
	switch ext := path.Ext(fname); {
	case fi.IsDir():
		return &Book{Title: fname, Path: p, IsDir: true, Size: dirSize(p), Modified: fi.ModTime()}
	case chapterExts[strings.ToLower(ext)]:
		return &Book{Title: strings.TrimSuffix(fname, ext), Path: p, Size: fi.Size(), Modified: fi.ModTime()}
	}
	return nil
}

// finish numbers and links the series' chapters, which are in order, takes
// its dates from them, and loads its metadata.
func (s *Series) finish(seriesRoot string, chapterInfo func(*Book) *chapterMeta) {
	for i, b := range s.Books {
		b.Number = i + 1
		b.Series = s
		b.ID = makeID("book", s.Name, filepath.Base(b.Path))
		if b.Modified.After(s.Modified) {
			s.Modified = b.Modified
		}
		if i == 0 || b.Modified.Before(s.Created) {
			s.Created = b.Modified
		}
	}
	s.loadMeta(seriesRoot, chapterInfo)
}

// loadMeta reads series metadata, in order of preference, from:
//  1. ComicInfo.xml in the library's series folder;
//  2. the copy in <data>/series/<name>/ComicInfo.xml;
//  3. the ComicInfo.xml of the newest chapter (last in name order) that
//     has one, which is then copied to (2); if none has one and the newest
//     chapter is an EPUB, the author and description from its package
//     document (not copied). Skipped for a series with IgnoreChapterMeta.
//
// Going back from the newest chapter finds the series info Mihon and Suwayomi
// write into each chapter they download, also when newer chapters were added
// from elsewhere. Mihon's local source also tries every chapter, in no
// particular order, where shelf prefers the newest.
//
// For (3), whether a chapter has a ComicInfo.xml is asked of chapterInfo
// (Catalog.chapterInfo, which keeps the answer in chapters.json), so a series
// without metadata doesn't read its chapters again on every start.
//
// Unreadable files are logged and ignored.
func (s *Series) loadMeta(seriesRoot string, chapterInfo func(*Book) *chapterMeta) {
	var raw []byte
	var err error
	var parsed *comicInfo // case (3) with an EPUB, or with copies disabled
	copyPath := ""
	if seriesRoot != "" {
		copyPath = filepath.Join(seriesRoot, s.Name, comicInfoName)
	}

	switch {
	case s.MetaSrc != "": // (1) set by scanSeries
		raw, err = readSmallFile(s.MetaSrc)
	case copyPath != "" && fileExists(copyPath): // (2)
		s.MetaSrc = copyPath
		raw, err = readSmallFile(copyPath)
	case s.IgnoreChapterMeta:
		s.MetaSrc = copyPath // watch for a copy being placed by hand
	case len(s.Books) > 0: // (3)
		newest := s.Books[len(s.Books)-1]
		src := s.newestWithComicInfo(chapterInfo)
		if src == nil && isEpub(newest) { // an EPUB: author and description only
			s.MetaSrc = copyPath // watch for a copy being placed by hand
			if e, eerr := readEpubInfo(newest.Path); eerr != nil {
				log.Printf("WARN: series %q: ignoring unreadable EPUB metadata in %s: %v", s.Name, newest.Path, eerr)
			} else {
				parsed = &comicInfo{Summary: e.Summary, Authors: e.Authors, Genres: []string{}, Tags: []string{}}
			}
			break
		}
		if copyPath == "" { // copies disabled: watch the chapter
			if src == nil {
				src = newest
			}
			// Read again: the cache keeps only the chapter fields.
			s.MetaSrc = comicInfoSource(src)
			parsed, err = readBookComicInfo(src)
			break
		}
		if src == nil { // none, or unreadable (logged there)
			s.MetaSrc = copyPath // watch for a copy being placed by hand
			break
		}
		raw, err = readBookComicInfoRaw(src) // the file itself, to copy
		switch {
		case err != nil || raw == nil:
			s.MetaSrc = copyPath
		default:
			if werr := writeAtomic(filepath.Dir(copyPath), comicInfoName, bytes.NewReader(raw)); werr != nil {
				log.Printf("WARN: series %q: could not save ComicInfo.xml copy: %v", s.Name, werr)
				s.MetaSrc = comicInfoSource(src)
			} else {
				s.MetaSrc, s.metaCopied = copyPath, true
			}
		}
	default:
		s.MetaSrc = copyPath
	}

	var info *comicInfo
	if err == nil && raw != nil {
		info, err = parseComicInfo(bytes.NewReader(raw))
	}
	if info == nil && err == nil {
		info = parsed
	}
	if err != nil {
		log.Printf("WARN: ignoring unreadable ComicInfo for series %q (%s): %v", s.Name, s.MetaSrc, err)
		info = nil
	}
	s.MetaMtime = time.Time{}
	if fi, statErr := os.Stat(s.MetaSrc); s.MetaSrc != "" && statErr == nil {
		s.MetaMtime = fi.ModTime()
	}

	s.Meta = seriesMeta{Title: s.Name, Genres: []string{}, Tags: []string{}, Authors: []authorDTO{}}
	if info == nil {
		return
	}
	if info.Series != "" {
		s.Meta.Title = info.Series
	}
	s.Meta.Summary, s.Meta.Status, s.Meta.Publisher = info.Summary, info.Status, info.Publisher
	s.Meta.PublishingFinished = info.PublishingFinished
	s.Meta.Genres, s.Meta.Tags = info.Genres, info.Tags
	if info.Authors != nil {
		s.Meta.Authors = info.Authors
	}
}

// newestWithComicInfo returns the newest chapter that has a ComicInfo.xml,
// or nil. EPUBs are skipped: their metadata comes from the package document.
func (s *Series) newestWithComicInfo(chapterInfo func(*Book) *chapterMeta) *Book {
	for i := len(s.Books) - 1; i >= 0; i-- {
		if b := s.Books[i]; !isEpub(b) && chapterInfo(b) != nil {
			return b
		}
	}
	return nil
}

func fileExists(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && !fi.IsDir()
}

// dirSize sums the sizes of the images in a chapter folder.
func dirSize(dir string) int64 {
	var total int64
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		p := filepath.Join(dir, e.Name())
		if e.IsDir() || strings.HasPrefix(e.Name(), ".") || imageMediaType(e.Name(), func() []byte { return fileHead(p) }) == "" {
			continue
		}
		if fi, err := e.Info(); err == nil {
			total += fi.Size()
		}
	}
	return total
}

// naturalCompare orders strings case-insensitively, comparing digit runs by
// numeric value, so "Chapter 2" < "Chapter 10". Letters are lowercased one
// at a time, like strings.ToLower would, without allocating: sorting calls
// this often.
func naturalCompare(a, b string) int {
	i, j := 0, 0
	for i < len(a) && j < len(b) {
		if isDigit(a[i]) && isDigit(b[j]) {
			si, sj := i, j
			for i < len(a) && isDigit(a[i]) {
				i++
			}
			for j < len(b) && isDigit(b[j]) {
				j++
			}
			na := strings.TrimLeft(a[si:i], "0")
			nb := strings.TrimLeft(b[sj:j], "0")
			if len(na) != len(nb) {
				return len(na) - len(nb)
			}
			if c := strings.Compare(na, nb); c != 0 {
				return c
			}
			continue
		}
		ra, wa := utf8.DecodeRuneInString(a[i:])
		rb, wb := utf8.DecodeRuneInString(b[j:])
		// Invalid UTF-8 decodes as utf8.RuneError, as strings.ToLower makes it.
		if ra, rb = unicode.ToLower(ra), unicode.ToLower(rb); ra != rb {
			return int(ra) - int(rb)
		}
		i += wa
		j += wb
	}
	switch {
	case i < len(a):
		return 1
	case j < len(b):
		return -1
	}
	return strings.Compare(a, b) // deterministic tie-break
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }
