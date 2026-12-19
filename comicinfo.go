package main

import (
	"archive/zip"
	"bytes"
	"encoding/binary"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf16"
)

// ComicInfo.xml support.
//
// Series metadata comes from <series>/ComicInfo.xml in the library, else from
// the copy in the data dir's series folder, else from the latest chapter's
// ComicInfo.xml, which is then copied there (Mihon and Suwayomi write the
// series info into every chapter they download). Chapter metadata (title,
// number, translator, date) comes from each chapter's own ComicInfo.xml, read
// in the background after startup or when a series' chapter list is
// requested, and kept until the chapter changes (see infocache.go).
// ZIP, tar and EPUB chapters read just that one file. A RAR has no index of
// its files, so finding ComicInfo.xml means a seek per entry across the whole
// archive, and in a solid RAR decoding everything before it (often the last
// file). On a hard disk that makes a series of .cbr chapters slow to list the
// first time: about 0.3 s a chapter, against 0.03 s for a .cbz.

const comicInfoName = "ComicInfo.xml"

// comicInfoXML matches elements by local name, so namespaced extras such as
// <ty:PublishingStatusTachiyomi> are picked up too.
type comicInfoXML struct {
	Title       string `xml:"Title"`
	Series      string `xml:"Series"`
	Number      string `xml:"Number"`
	Summary     string `xml:"Summary"`
	Writer      string `xml:"Writer"`
	Penciller   string `xml:"Penciller"`
	Inker       string `xml:"Inker"`
	Colorist    string `xml:"Colorist"`
	Letterer    string `xml:"Letterer"`
	CoverArtist string `xml:"CoverArtist"`
	Editor      string `xml:"Editor"`
	Translator  string `xml:"Translator"`
	Publisher   string `xml:"Publisher"`
	Genre       string `xml:"Genre"`
	Tags        string `xml:"Tags"`
	Year        string `xml:"Year"`
	Month       string `xml:"Month"`
	Day         string `xml:"Day"`
	Status      string `xml:"PublishingStatusTachiyomi"`
	Categories  string `xml:"Categories"` // <ty:Categories>: Mihon library categories
}

// comicInfo is what shelf uses of a ComicInfo.xml, or of an EPUB's package
// document (see readEpubInfo).
type comicInfo struct {
	Title, Series, Number, Summary, Publisher string
	Status                                    string // Komga status: ONGOING, ENDED, ABANDONED, HIATUS, or ""
	PublishingFinished                        bool   // ENDED, but not all of it is available (Mihon's "Publishing finished")
	Genres, Tags                              []string
	Authors                                   []authorDTO // creators (not translators)
	Translators                               []string
	ReleaseDate                               string // YYYY-MM-DD or ""
}

// xmlDecoder reads an XML document (ComicInfo.xml, EPUB package files) as
// UTF-8 whatever encoding it declares, like Mihon, which always reads
// ComicInfo.xml as UTF-8: some tools declare "utf-16" in files that are
// UTF-8, and plain-ASCII files often declare other encodings. A file that
// really is UTF-16 (starting with a UTF-16 byte order mark) is converted
// first. Text that isn't valid UTF-8 fails to parse.
func xmlDecoder(data []byte) *xml.Decoder {
	dec := xml.NewDecoder(bytes.NewReader(utf16ToUTF8(data)))
	dec.CharsetReader = func(_ string, in io.Reader) (io.Reader, error) { return in, nil }
	return dec
}

// utf16ToUTF8 converts data starting with a UTF-16 byte order mark to UTF-8
// (without the mark); other data is returned as is.
func utf16ToUTF8(data []byte) []byte {
	var order binary.ByteOrder
	switch {
	case len(data) >= 2 && data[0] == 0xff && data[1] == 0xfe:
		order = binary.LittleEndian
	case len(data) >= 2 && data[0] == 0xfe && data[1] == 0xff:
		order = binary.BigEndian
	default:
		return data
	}
	units := make([]uint16, (len(data)-2)/2)
	for i := range units {
		units[i] = order.Uint16(data[2+2*i:])
	}
	return []byte(string(utf16.Decode(units)))
}

func parseComicInfo(r io.Reader) (*comicInfo, error) {
	data, err := io.ReadAll(io.LimitReader(r, 1<<20))
	if err != nil {
		return nil, err
	}
	var x comicInfoXML
	if err := xmlDecoder(data).Decode(&x); err != nil {
		return nil, err
	}

	ci := &comicInfo{
		Title:     strings.TrimSpace(x.Title),
		Series:    strings.TrimSpace(x.Series),
		Number:    strings.TrimSpace(x.Number),
		Summary:   strings.TrimSpace(x.Summary),
		Publisher: strings.TrimSpace(x.Publisher),
		Genres:    splitList(x.Genre),
		// Mihon shows Genre, Tags and Categories together as genres; so does
		// the extension with Komga's genres and tags.
		Tags: splitList(x.Tags + "," + x.Categories),
	}
	ci.Status, ci.PublishingFinished = komgaStatus(x.Status)
	// Role names as Komga uses them; the extension shows writer as Author
	// and penciller as Artist.
	for _, r := range []struct{ role, names string }{
		{"writer", x.Writer}, {"penciller", x.Penciller}, {"inker", x.Inker},
		{"colorist", x.Colorist}, {"letterer", x.Letterer}, {"cover", x.CoverArtist},
		{"editor", x.Editor},
	} {
		for _, n := range splitList(r.names) {
			ci.Authors = append(ci.Authors, authorDTO{Name: n, Role: r.role})
		}
	}
	ci.Translators = splitList(x.Translator)
	ci.ReleaseDate = releaseDate(x.Year, x.Month, x.Day)
	return ci, nil
}

// splitList splits a comma-separated ComicInfo field, dropping blanks and duplicates.
func splitList(s string) []string {
	out := []string{}
	seen := map[string]bool{}
	for _, p := range strings.Split(s, ",") {
		p = strings.TrimSpace(p)
		if k := strings.ToLower(p); p != "" && !seen[k] {
			seen[k] = true
			out = append(out, p)
		}
	}
	return out
}

// komgaStatus maps Mihon's PublishingStatusTachiyomi values to Komga's.
// "Publishing finished" is ENDED with publishingFinished set (see
// toSeriesDTO). Komga has nothing for "Licensed", which stays unknown.
func komgaStatus(s string) (status string, publishingFinished bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "ongoing":
		return "ONGOING", false
	case "completed":
		return "ENDED", false
	case "publishing finished":
		return "ENDED", true
	case "cancelled", "canceled":
		return "ABANDONED", false
	case "on hiatus", "hiatus":
		return "HIATUS", false
	}
	return "", false
}

// releaseDate builds a YYYY-MM-DD date from ComicInfo's Year, Month and Day:
// "" without a valid year; a missing or invalid month or day, or a day the
// month doesn't have, falls back to the 1st.
func releaseDate(y, m, d string) string {
	year, err := strconv.Atoi(strings.TrimSpace(y))
	if err != nil || year < 1 || year > 9999 {
		return ""
	}
	month, err := strconv.Atoi(strings.TrimSpace(m))
	if err != nil || month < 1 || month > 12 {
		month = 1
	}
	day, err := strconv.Atoi(strings.TrimSpace(d))
	if err != nil || day < 1 || day > 31 {
		day = 1
	}
	t := time.Date(year, time.Month(month), day, 0, 0, 0, 0, time.UTC)
	if t.Day() != day { // e.g. 31 February
		t = time.Date(year, time.Month(month), 1, 0, 0, 0, 0, time.UTC)
	}
	return t.Format("2006-01-02")
}

// readComicInfoZip returns the raw ComicInfo.xml of a zip, preferring one at
// the root. Returns nil, nil if the archive has none.
func readComicInfoZip(p string) ([]byte, error) {
	r, err := zip.OpenReader(p)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	var found *zip.File
	for _, f := range r.File {
		if strings.EqualFold(path.Base(f.Name), comicInfoName) && !strings.HasPrefix(f.Name, "__MACOSX/") {
			if found == nil || !strings.Contains(f.Name, "/") {
				found = f
			}
		}
	}
	if found == nil {
		return nil, nil
	}
	rc, err := found.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(rc, 1<<20+1))
	if err == nil && len(data) > 1<<20 {
		err = errors.New("ComicInfo.xml larger than 1 MB")
	}
	return data, err
}

// comicInfoSource is the file a chapter's ComicInfo would come from: the
// XML inside a chapter folder, or the archive itself.
func comicInfoSource(b *Book) string {
	if b.IsDir {
		return filepath.Join(b.Path, comicInfoName)
	}
	return b.Path
}

// readBookComicInfoRaw returns a chapter's raw ComicInfo.xml, or nil, nil if
// it has none.
func readBookComicInfoRaw(b *Book) ([]byte, error) {
	if isEpub(b) {
		return nil, nil // EPUB metadata comes from its package document, as in Mihon
	}
	if b.IsDir {
		data, err := readSmallFile(comicInfoSource(b))
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return data, err
	}
	format, err := archiveFormat(b.Path)
	if err != nil {
		return nil, err
	}
	switch format {
	case "rar":
		return readComicInfoRar(b.Path)
	case "tar":
		return readComicInfoTar(b.Path)
	}
	return readComicInfoZip(b.Path)
}

// readBookComicInfo returns a chapter's parsed ComicInfo, or nil, nil if it has none.
func readBookComicInfo(b *Book) (*comicInfo, error) {
	if isEpub(b) {
		return readEpubInfo(b.Path)
	}
	data, err := readBookComicInfoRaw(b)
	if err != nil || data == nil {
		return nil, err
	}
	return parseComicInfo(bytes.NewReader(data))
}

// ---- chapter list -----------------------------------------------------------

// chapter is a book plus its ComicInfo (nil if none), displayed title and number.
type chapter struct {
	*Book
	info      *comicInfo
	title     string
	number    float64
	numberStr string
}

// chapters returns a series' chapters in filename order with their metadata.
// Numbers are recognized as Mihon's local source does (see chapterNumbers).
// Titles are made unique (see uniqueTitles).
func (c *Catalog) chapters(s *Series) []chapter {
	c.listing.Add(1)
	defer c.listing.Add(-1)
	out := make([]chapter, len(s.Books))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8) // read up to 8 archives at once (RARs: 1, see rarInfoReads)
	for i, b := range s.Books {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int, b *Book) {
			defer func() { <-sem; wg.Done() }()
			out[i] = chapter{Book: b}
			if !s.IgnoreChapterMeta {
				out[i].info = c.chapterInfo(b)
			}
		}(i, b)
	}
	wg.Wait()
	c.infos.save()

	for i := range out {
		ch := &out[i]
		ch.title = ch.Book.Title
		if ch.info != nil && ch.info.Title != "" {
			ch.title = ch.info.Title
		}
	}
	// Before uniqueTitles: numbers are read from the titles as they are.
	c.notes.report(s, "numbers",
		"chapters without a recognizable number (number -2, listed last by the extension):",
		chapterNumbers(s.Meta.Title, out))
	c.notes.report(s, "titles",
		"chapters sharing a title were renamed so Suwayomi and Mihon keep them apart:",
		uniqueTitles(out))
	return out
}

// noChapterNumber is sent for chapters without a recognizable number. Mihon
// and Suwayomi treat -2 as a number the source left out on purpose and keep
// it; with -1 they would re-read the chapter name the extension builds, which
// by default ends in the file size ("{number} - {title} ({size})"), and take
// the size for the chapter number.
const noChapterNumber = -2

// chapterNumbers numbers chapters like Mihon's local source and its chapter
// sync, in two passes over the whole list, from the newest chapter:
//
//  1. the file and folder names (without extension), recognized but not
//     filled in. A ComicInfo <Number> that parses as a number wins.
//  2. the displayed titles (ComicInfo <Title>, else the name) of chapters
//     still without a number, now also filled in from their neighbours.
//
// Unlike Mihon's local source, which reads each file name on its own, pass 1
// reads the names together, so a number every similar name shares (a group
// tag, a year) is left out: "Group 2 Chapter 387" is 387, not 2.
//
// Chapters left without a number get noChapterNumber. It returns one log line
// listing them, or none.
func chapterNumbers(seriesTitle string, out []chapter) []string {
	// Index i in the passes is chapter len(out)-1-i: newest first.
	at := func(i int) *chapter { return &out[len(out)-1-i] }
	list := make([]numberedChapter, len(out))
	for i := range list {
		ch := at(i)
		list[i] = numberedChapter{name: ch.Book.Title, number: -1}
		if ch.info != nil {
			if v, ok := comicInfoNumber(ch.info.Number); ok {
				list[i].number = v
			}
		}
	}
	for i, numbering := range recognizeChapterNumbers(seriesTitle, list, false) {
		list[i].name = at(i).title
		if numbering.chapter != "" {
			list[i].number = chapterNumberToFloat(numbering.chapter)
		}
	}
	var missing []string
	for i, numbering := range parseChapterNumbers(seriesTitle, list) {
		ch := at(i)
		if numbering.chapter == "" {
			ch.number, ch.numberStr = noChapterNumber, ""
			missing = append(missing, filepath.Base(ch.Book.Path))
			continue
		}
		ch.number, ch.numberStr = chapterNumberToFloat(numbering.chapter), numbering.chapter
	}
	if len(missing) == 0 {
		return nil
	}
	slices.SortFunc(missing, naturalCompare)
	return []string{fmt.Sprintf("    %d of %d chapters: %s", len(missing), len(out), listSome(missing))}
}

// listSome joins up to 5 names, noting how many more there are.
func listSome(names []string) string {
	const limit = 5
	if len(names) <= limit {
		return strings.Join(names, ", ")
	}
	return fmt.Sprintf("%s, and %d more", strings.Join(names[:limit], ", "), len(names)-limit)
}

// comicInfoNumber parses a ComicInfo <Number>; ok is false unless it is a
// finite number.
func comicInfoNumber(s string) (v float64, ok bool) {
	v, err := strconv.ParseFloat(s, 64)
	return v, err == nil && !math.IsInf(v, 0) && !math.IsNaN(v)
}

// logChapterMetaUse logs, once chapter metadata has been read at startup,
// which series take chapter titles or numbers from metadata inside the
// chapter files: otherwise nothing shows it, and these are the series an
// ignore-chapter-metadata file would change. It also points out marked
// series still showing a ComicInfo.xml that shelf copied from a chapter
// before the marker was added. Only cached metadata is used: nothing is read.
func (c *Catalog) logChapterMetaUse() {
	var using, leftover []string
	for _, s := range c.current().series {
		if !s.IgnoreChapterMeta {
			if c.usesChapterMeta(s) {
				using = append(using, "    "+s.Name)
			}
		} else if c.copiedFromChapter(s) {
			leftover = append(leftover, "    "+s.MetaSrc)
		}
	}
	if len(using) > 0 {
		log.Printf("series: %d series take chapter titles or numbers from metadata inside the chapters; "+
			"to use the file names instead, put an empty %s file in the series folder:\n%s",
			len(using), ignoreChapterMetaName, strings.Join(using, "\n"))
	}
	if len(leftover) > 0 {
		log.Printf("series: %d series ignore chapter metadata but still show a ComicInfo.xml copied from a chapter; "+
			"delete it to show none:\n%s", len(leftover), strings.Join(leftover, "\n"))
	}
}

// usesChapterMeta reports whether a chapter of s has cached metadata that
// sets its title (other than its file name) or its number.
func (c *Catalog) usesChapterMeta(s *Series) bool {
	for _, b := range s.Books {
		mod, size := infoStamp(b)
		e := c.infos.get(b, mod, size)
		if e == nil || e.Info == nil {
			continue
		}
		if t := e.Info.Title; t != "" && t != b.Title {
			return true
		}
		if _, ok := comicInfoNumber(e.Info.Number); ok {
			return true
		}
	}
	return false
}

// copiedFromChapter reports whether s shows the ComicInfo.xml copy in its
// data folder and the copy matches a chapter's cached metadata, i.e. shelf
// made it rather than someone placing it by hand.
func (c *Catalog) copiedFromChapter(s *Series) bool {
	if c.seriesRoot == "" || s.MetaSrc != filepath.Join(c.seriesRoot, s.Name, comicInfoName) {
		return false
	}
	raw, err := readSmallFile(s.MetaSrc)
	if err != nil {
		return false
	}
	copied, err := parseComicInfo(bytes.NewReader(raw))
	if err != nil {
		return false
	}
	c.infos.mu.Lock()
	defer c.infos.mu.Unlock()
	for _, b := range s.Books {
		if e := c.infos.m[b.ID]; e != nil && e.Info != nil && reflect.DeepEqual(e.Info, copied) {
			return true
		}
	}
	return false
}

// seriesLog logs a per-series note once, and again only when it changes: the
// chapter list is built on every request, so logging each time would flood
// the journal.
type seriesLog struct {
	mu   sync.Mutex
	last map[string]string // series ID + kind -> lines last logged
}

func (l *seriesLog) report(s *Series, kind, header string, lines []string) {
	key, msg := s.ID+"\x00"+kind, strings.Join(lines, "\n")
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.last[key] == msg {
		return
	}
	if l.last == nil {
		l.last = map[string]string{}
	}
	if msg == "" {
		delete(l.last, key) // resolved: log again if it comes back
		return
	}
	l.last[key] = msg
	log.Printf("series %q: %s\n%s", s.Name, header, msg)
}

// uniqueTitles makes chapter titles unique within a series. Clients name a
// chapter's folders after its name and scanlator (the extension's translators),
// so with a name template like "{title}", chapters sharing a ComicInfo <Title>
// (e.g. "Chapter") would share one folder:
//
//   - Suwayomi names both the page cache and the download folder this way, so
//     they would all show whichever was read first, downloaded or not.
//   - Mihon caches pages by URL, but names download folders this way unless
//     the chapter name hash setting is on (off by default on new installs),
//     so downloading one would make the others look downloaded.
//
// Titles used by a single chapter are kept. Each chapter in a group sharing a
// title falls back to its file/folder name without extension, then with it,
// then the shared title plus its position. Comparison ignores case and
// surrounding spaces, to be safe on case-insensitive filesystems.
//
// It returns one line per renamed chapter, for the log.
func uniqueTitles(out []chapter) []string {
	var renames []string
	key := func(s string) string { return strings.ToLower(strings.TrimSpace(s)) }
	count := map[string]int{}
	for _, ch := range out {
		count[key(ch.title)]++
	}
	taken := map[string]bool{} // titles already in use, kept or assigned
	for _, ch := range out {
		if count[key(ch.title)] == 1 {
			taken[key(ch.title)] = true
		}
	}
	for i := range out {
		ch := &out[i]
		if count[key(ch.title)] == 1 {
			continue
		}
		candidates := []string{
			ch.Book.Title,
			filepath.Base(ch.Book.Path),
			fmt.Sprintf("%s (%d)", ch.title, ch.Book.Number),
		}
		shared := ch.title
		ch.title = candidates[len(candidates)-1] // positions are unique: last resort
		for _, c := range candidates {
			if c != "" && !taken[key(c)] {
				ch.title = c
				break
			}
		}
		taken[key(ch.title)] = true
		renames = append(renames, fmt.Sprintf("    %s: %q -> %q", filepath.Base(ch.Book.Path), shared, ch.title))
	}
	return renames
}
