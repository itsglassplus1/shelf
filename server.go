package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// ---- JSON shapes ------------------------------------------------------------
// These mirror the Komga extension's Dto.kt. Every field it declares without a
// default must be present, so all of them are always sent.

type pageWrapper[T any] struct {
	Content          []T  `json:"content"`
	Empty            bool `json:"empty"`
	First            bool `json:"first"`
	Last             bool `json:"last"`
	Number           int  `json:"number"`
	NumberOfElements int  `json:"numberOfElements"`
	Size             int  `json:"size"`
	TotalElements    int  `json:"totalElements"`
	TotalPages       int  `json:"totalPages"`
}

type libraryDTO struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type authorDTO struct {
	Name string `json:"name"`
	Role string `json:"role"`
}

type seriesMetadataDTO struct {
	Status               string   `json:"status"`
	Created              string   `json:"created"`
	LastModified         string   `json:"lastModified"`
	Title                string   `json:"title"`
	TitleSort            string   `json:"titleSort"`
	Summary              string   `json:"summary"`
	SummaryLock          bool     `json:"summaryLock"`
	ReadingDirection     string   `json:"readingDirection"`
	ReadingDirectionLock bool     `json:"readingDirectionLock"`
	Publisher            string   `json:"publisher"`
	PublisherLock        bool     `json:"publisherLock"`
	AgeRating            *int     `json:"ageRating"`
	AgeRatingLock        bool     `json:"ageRatingLock"`
	Language             string   `json:"language"`
	LanguageLock         bool     `json:"languageLock"`
	Genres               []string `json:"genres"`
	GenresLock           bool     `json:"genresLock"`
	Tags                 []string `json:"tags"`
	TagsLock             bool     `json:"tagsLock"`
	TotalBookCount       *int     `json:"totalBookCount"`
}

type booksMetadataDTO struct {
	Authors       []authorDTO `json:"authors"`
	Tags          []string    `json:"tags"`
	ReleaseDate   *string     `json:"releaseDate"`
	Summary       string      `json:"summary"`
	SummaryNumber string      `json:"summaryNumber"`
	Created       string      `json:"created"`
	LastModified  string      `json:"lastModified"`
}

type seriesDTO struct {
	ID               string            `json:"id"`
	LibraryID        string            `json:"libraryId"`
	Name             string            `json:"name"`
	Created          string            `json:"created"`
	LastModified     string            `json:"lastModified"`
	FileLastModified string            `json:"fileLastModified"`
	BooksCount       int               `json:"booksCount"`
	Oneshot          bool              `json:"oneshot"`
	Metadata         seriesMetadataDTO `json:"metadata"`
	BooksMetadata    booksMetadataDTO  `json:"booksMetadata"`
}

type mediaDTO struct {
	Status               string `json:"status"`
	MediaType            string `json:"mediaType"`
	PagesCount           int    `json:"pagesCount"`
	MediaProfile         string `json:"mediaProfile"`
	EpubDivinaCompatible bool   `json:"epubDivinaCompatible"`
}

type bookMetadataDTO struct {
	Title           string      `json:"title"`
	TitleLock       bool        `json:"titleLock"`
	Summary         string      `json:"summary"`
	SummaryLock     bool        `json:"summaryLock"`
	Number          string      `json:"number"`
	NumberLock      bool        `json:"numberLock"`
	NumberSort      float64     `json:"numberSort"`
	NumberSortLock  bool        `json:"numberSortLock"`
	ReleaseDate     *string     `json:"releaseDate"`
	ReleaseDateLock bool        `json:"releaseDateLock"`
	Authors         []authorDTO `json:"authors"`
	AuthorsLock     bool        `json:"authorsLock"`
	Tags            []string    `json:"tags"`
	TagsLock        bool        `json:"tagsLock"`
}

type bookDTO struct {
	ID               string          `json:"id"`
	SeriesID         string          `json:"seriesId"`
	SeriesTitle      string          `json:"seriesTitle"`
	LibraryID        string          `json:"libraryId"`
	Name             string          `json:"name"`
	Number           float64         `json:"number"`
	Created          string          `json:"created"`
	LastModified     string          `json:"lastModified"`
	FileLastModified string          `json:"fileLastModified"`
	SizeBytes        int64           `json:"sizeBytes"`
	Size             string          `json:"size"`
	Media            mediaDTO        `json:"media"`
	Metadata         bookMetadataDTO `json:"metadata"`
	Oneshot          bool            `json:"oneshot"`
}

type pageDTO struct {
	Number    int    `json:"number"`
	FileName  string `json:"fileName"`
	MediaType string `json:"mediaType"`
}

func ts(t time.Time) string { return t.UTC().Format(time.RFC3339) }

func toSeriesDTO(s *Series) seriesDTO {
	m := s.Meta
	status := m.Status
	if status == "" {
		status = "UNKNOWN" // shown as Unknown by the extension
	}
	// The extension shows ENDED as Publishing finished when Komga expects
	// more books than there are, so say there is one more.
	var totalBookCount *int
	if m.Status == "ENDED" && m.PublishingFinished {
		n := len(s.Books) + 1
		totalBookCount = &n
	}
	return seriesDTO{
		ID: s.ID, LibraryID: s.LibraryID, Name: s.Name,
		Created: ts(s.Created), LastModified: ts(s.Modified), FileLastModified: ts(s.DirMtime),
		BooksCount: len(s.Books), Oneshot: s.Oneshot,
		Metadata: seriesMetadataDTO{
			Status: status, Created: ts(s.Created), LastModified: ts(s.Modified),
			Title: m.Title, TitleSort: m.Title, Summary: m.Summary, Publisher: m.Publisher,
			Genres: m.Genres, Tags: m.Tags, TotalBookCount: totalBookCount,
		},
		// The extension takes Author/Artist from the books' aggregated authors.
		BooksMetadata: booksMetadataDTO{
			Authors: displayAuthors(m.Authors), Tags: []string{},
			Created: ts(s.Created), LastModified: ts(s.Modified),
		},
	}
}

// otherArtistRoles are the roles Mihon's local source joins into Artist
// after the pencillers, in its order.
var otherArtistRoles = []string{"inker", "colorist", "letterer", "cover"}

// displayAuthors returns authors with, after them, every inker, colorist,
// letterer and cover artist again as a penciller: the extension shows only
// pencillers as Artist, while Mihon's local source joins all of these.
// The filter menus keep the real roles (they use the series metadata).
func displayAuthors(authors []authorDTO) []authorDTO {
	out := append([]authorDTO{}, authors...) // never nil: sent as []
	seen := map[string]bool{}
	for _, a := range authors {
		if a.Role == "penciller" {
			seen[strings.ToLower(a.Name)] = true
		}
	}
	for _, role := range otherArtistRoles {
		for _, a := range authors {
			if k := strings.ToLower(a.Name); a.Role == role && !seen[k] {
				seen[k] = true
				out = append(out, authorDTO{Name: a.Name, Role: "penciller"})
			}
		}
	}
	return out
}

func toBookDTO(ch chapter) bookDTO {
	b := ch.Book
	mediaType := "application/zip"
	switch ext := strings.ToLower(filepath.Ext(b.Path)); {
	case b.IsDir:
		mediaType = "application/x-directory"
	case ext == ".cbr" || ext == ".rar":
		mediaType = "application/x-rar-compressed"
	case ext == ".cbt" || ext == ".tar":
		mediaType = "application/x-tar"
	case ext == ".epub":
		mediaType = "application/epub+zip" // offered as image pages (mediaProfile DIVINA)
	}
	authors := []authorDTO{}
	var releaseDate *string
	if ch.info != nil {
		authors = append(authors, ch.info.Authors...)
		for _, t := range ch.info.Translators {
			authors = append(authors, authorDTO{Name: t, Role: "translator"}) // shown as scanlator
		}
		if ch.info.ReleaseDate != "" {
			releaseDate = &ch.info.ReleaseDate // used as the chapter date
		}
	}
	return bookDTO{
		ID: b.ID, SeriesID: b.Series.ID, SeriesTitle: b.Series.Meta.Title, LibraryID: b.Series.LibraryID,
		Name: b.Title, Number: ch.number,
		Created: ts(b.Modified), LastModified: ts(b.Modified), FileLastModified: ts(b.Modified),
		SizeBytes: b.Size, Size: humanSize(b.Size),
		// pagesCount is not used by the extension; counting would mean opening every archive.
		Media: mediaDTO{Status: "READY", MediaType: mediaType, MediaProfile: "DIVINA"},
		Metadata: bookMetadataDTO{
			Title: ch.title, Number: ch.numberStr, NumberSort: ch.number,
			ReleaseDate: releaseDate, Authors: authors, Tags: []string{},
		},
		Oneshot: b.Series.Oneshot,
	}
}

// humanSize formats a chapter's size for the extension's {size} placeholder,
// which is in its default chapter name template.
func humanSize(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

// paginate slices items into Komga's page wrapper. size <= 0 means unpaged.
func paginate[T any](items []T, page, size int) pageWrapper[T] {
	total := len(items)
	if size <= 0 {
		page, size = 0, max(total, 1)
	}
	// Past the last page the result is empty; capping page keeps page*size
	// from overflowing (and going negative) on absurd ?page= values.
	page = min(max(page, 0), total/size+1)
	start := min(page*size, total)
	end := min(start+size, total)
	content := items[start:end]
	if content == nil {
		content = []T{}
	}
	totalPages := (total + size - 1) / size
	return pageWrapper[T]{
		Content: content, Empty: len(content) == 0, First: page == 0, Last: end >= total,
		Number: page, NumberOfElements: len(content), Size: size,
		TotalElements: total, TotalPages: totalPages,
	}
}

// ---- HTTP -------------------------------------------------------------------

type server struct {
	cat  *Catalog
	auth *authenticator // nil: no login required (SHELF_AUTH=off)
	mux  *http.ServeMux
}

func newServer(cat *Catalog, auth *authenticator) http.Handler {
	s := &server{cat: cat, auth: auth, mux: http.NewServeMux()}
	m := s.mux

	m.HandleFunc("GET /api/v1/libraries", s.libraries)
	m.HandleFunc("POST /api/v1/series/list", s.seriesList)
	m.HandleFunc("GET /api/v1/series/{id}", s.seriesDetail)
	m.HandleFunc("GET /api/v1/series/{id}/books", s.seriesBooks)
	m.HandleFunc("GET /api/v1/series/{id}/thumbnail", s.seriesThumbnail)
	m.HandleFunc("GET /api/v1/books/{id}", s.bookDetail)
	m.HandleFunc("GET /api/v1/books/{id}/pages", s.bookPages)
	m.HandleFunc("GET /api/v1/books/{id}/pages/{n}", s.bookPage)
	m.HandleFunc("GET /api/v1/books/{id}/thumbnail", s.bookThumbnail)

	// Features this server doesn't have (book search, collections, read
	// lists): answer with empty results so they simply stay empty.
	emptyPage := func(w http.ResponseWriter, r *http.Request) { writeJSON(w, paginate([]struct{}{}, 0, 20)) }
	m.HandleFunc("POST /api/v1/books/list", emptyPage)
	m.HandleFunc("GET /api/v1/collections", emptyPage)
	m.HandleFunc("GET /api/v1/readlists", emptyPage)

	// Mihon's Komga tracker (separate from the extension) syncs read progress
	// here. shelf keeps no read progress: answer 404, which Mihon handles,
	// without logging it as an unknown request every time.
	m.HandleFunc("/api/v2/series/{id}/read-progress/tachiyomi", http.NotFound)
	m.HandleFunc("/api/v1/readlists/{id}/read-progress/tachiyomi", http.NotFound)

	// Values for the extension's filter menus, collected from series metadata.
	m.HandleFunc("GET /api/v1/genres", s.stringFacet(func(m seriesMeta) []string { return m.Genres }))
	m.HandleFunc("GET /api/v1/tags", s.stringFacet(func(m seriesMeta) []string { return m.Tags }))
	m.HandleFunc("GET /api/v1/publishers", s.stringFacet(func(m seriesMeta) []string {
		if m.Publisher == "" {
			return nil
		}
		return []string{m.Publisher}
	}))
	m.HandleFunc("GET /api/v1/authors", s.authors)

	m.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "ok\n") })
	m.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		log.Printf("WARN: unhandled request %s %s", r.Method, r.URL.RequestURI())
		http.NotFound(w, r)
	})
	return s
}

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/healthz" {
		// Checked first, so refused requests cause no library checks or disk reads.
		if !s.auth.allow(w, r) {
			return
		}
		s.cat.noteRequest(false) // reading counts as activity; browse handlers also check for changes
	}
	s.mux.ServeHTTP(w, r)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(v); err != nil {
		log.Printf("ERROR: writing response: %v", err)
	}
}

// stringFacet answers with the distinct values of one metadata field across
// all series, in natural order.
func (s *server) stringFacet(field func(seriesMeta) []string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s.cat.noteRequest(true)
		seen := map[string]bool{}
		out := []string{}
		for _, se := range s.cat.current().series {
			for _, v := range field(se.Meta) {
				if !seen[v] {
					seen[v] = true
					out = append(out, v)
				}
			}
		}
		slices.SortFunc(out, naturalCompare)
		writeJSON(w, out)
	}
}

func (s *server) authors(w http.ResponseWriter, r *http.Request) {
	s.cat.noteRequest(true)
	seen := map[authorDTO]bool{}
	out := []authorDTO{}
	for _, se := range s.cat.current().series {
		for _, a := range se.Meta.Authors {
			if !seen[a] {
				seen[a] = true
				out = append(out, a)
			}
		}
	}
	slices.SortFunc(out, func(a, b authorDTO) int { return naturalCompare(a.Name, b.Name) })
	writeJSON(w, out)
}

func (s *server) libraries(w http.ResponseWriter, r *http.Request) {
	s.cat.noteRequest(true)
	out := []libraryDTO{}
	for _, l := range s.cat.current().libs {
		out = append(out, libraryDTO{ID: l.ID, Name: l.Name})
	}
	writeJSON(w, out)
}

type searchBody struct {
	Condition      json.RawMessage `json:"condition"`
	FullTextSearch *string         `json:"fullTextSearch"`
}

func (s *server) seriesList(w http.ResponseWriter, r *http.Request) {
	s.cat.noteRequest(true)
	q := r.URL.Query()
	page, _ := strconv.Atoi(q.Get("page"))
	size, err := strconv.Atoi(q.Get("size"))
	if err != nil || size <= 0 {
		size = 20
	}
	page, size = max(page, 0), min(size, 500)

	var body searchBody
	if r.Body != nil {
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
			http.Error(w, "bad request body", http.StatusBadRequest)
			return
		}
	}
	var terms []string
	if body.FullTextSearch != nil {
		terms = strings.Fields(strings.ToLower(unescapeLucene(*body.FullTextSearch)))
	}

	matches := compileCondition(body.Condition)
	var matched []*Series
	for _, se := range s.cat.current().series {
		if (len(terms) == 0 || matchesTerms(se.Meta.Title+"\n"+se.Name, terms)) && matches(se) {
			matched = append(matched, se)
		}
	}
	sortSeries(matched, q.Get("sort"))

	// Only the series on the page are converted.
	pg := paginate(matched, page, size)
	out := make([]seriesDTO, len(pg.Content))
	for i, se := range pg.Content {
		out[i] = toSeriesDTO(se)
	}
	writeJSON(w, pageWrapper[seriesDTO]{
		Content: out, Empty: pg.Empty, First: pg.First, Last: pg.Last,
		Number: pg.Number, NumberOfElements: pg.NumberOfElements, Size: pg.Size,
		TotalElements: pg.TotalElements, TotalPages: pg.TotalPages,
	})
}

// The extension backslash-escapes Lucene syntax; undo that for plain matching.
func unescapeLucene(s string) string {
	var b strings.Builder
	esc := false
	for _, r := range s {
		if r == '\\' && !esc {
			esc = true
			continue
		}
		esc = false
		b.WriteRune(r)
	}
	return b.String()
}

// matchesTerms: every search word must appear in the title or folder name
// (case-insensitive).
func matchesTerms(name string, terms []string) bool {
	lower := strings.ToLower(name)
	for _, t := range terms {
		if t == "and" || t == "or" || t == "not" {
			continue // the extension lowercases Lucene operators; treat them as noise
		}
		if !strings.Contains(lower, t) {
			return false
		}
	}
	return true
}

type operator struct {
	Operator string          `json:"operator"`
	Value    json.RawMessage `json:"value"`
}

// evalCondition evaluates the extension's condition tree against a series
// (see compileCondition).
func evalCondition(raw json.RawMessage, s *Series) bool {
	return compileCondition(raw)(s)
}

func matchAll(*Series) bool  { return true }
func matchNone(*Series) bool { return false }

// compileCondition parses the extension's condition tree once into a
// function that tests a series, rather than parsing the JSON again for
// every series: that was 87% of a series list page. Conditions on data this
// server doesn't have (read status, deleted), and ones it can't read, are
// treated as matching; there are no collections, so a collection condition
// never matches.
func compileCondition(raw json.RawMessage) func(*Series) bool {
	if len(raw) == 0 || string(raw) == "null" {
		return matchAll
	}
	var node map[string]json.RawMessage
	if err := json.Unmarshal(raw, &node); err != nil {
		return matchAll
	}
	var clauses []func(*Series) bool // every one must hold
	for key, val := range node {
		switch key {
		case "allOf", "anyOf":
			var children []json.RawMessage
			if json.Unmarshal(val, &children) != nil || len(children) == 0 {
				continue
			}
			subs := make([]func(*Series) bool, len(children))
			for i, c := range children {
				subs[i] = compileCondition(c)
			}
			if key == "allOf" {
				clauses = append(clauses, func(s *Series) bool {
					for _, f := range subs {
						if !f(s) {
							return false
						}
					}
					return true
				})
			} else {
				clauses = append(clauses, func(s *Series) bool {
					return slices.ContainsFunc(subs, func(f func(*Series) bool) bool { return f(s) })
				})
			}
		case "collectionId":
			return matchNone
		case "libraryId", "genre", "tag", "publisher", "seriesStatus", "author":
			var op operator
			if json.Unmarshal(val, &op) != nil || (op.Operator != "is" && op.Operator != "isNot") {
				continue
			}
			has, want := compileLeaf(key, op.Value), op.Operator == "is"
			clauses = append(clauses, func(s *Series) bool { return has(s) == want })
		}
	}
	switch len(clauses) {
	case 0:
		return matchAll
	case 1:
		return clauses[0]
	}
	return func(s *Series) bool {
		for _, f := range clauses {
			if !f(s) {
				return false
			}
		}
		return true
	}
}

// compileLeaf returns a test of whether a series has the given value for
// one field. A value it can't read matches no series.
func compileLeaf(key string, value json.RawMessage) func(*Series) bool {
	if key == "author" {
		var a authorDTO
		if json.Unmarshal(value, &a) != nil {
			return matchNone
		}
		return func(s *Series) bool {
			return slices.ContainsFunc(s.Meta.Authors, func(x authorDTO) bool {
				return strings.EqualFold(x.Name, a.Name) && strings.EqualFold(x.Role, a.Role)
			})
		}
	}
	var v string
	if json.Unmarshal(value, &v) != nil {
		return matchNone
	}
	eq := func(x string) bool { return strings.EqualFold(x, v) }
	switch key {
	case "libraryId":
		return func(s *Series) bool { return s.LibraryID == v }
	case "genre":
		return func(s *Series) bool { return slices.ContainsFunc(s.Meta.Genres, eq) }
	case "tag":
		return func(s *Series) bool { return slices.ContainsFunc(s.Meta.Tags, eq) }
	case "publisher":
		return func(s *Series) bool { return eq(s.Meta.Publisher) }
	case "seriesStatus":
		return func(s *Series) bool { return eq(s.Meta.Status) }
	}
	return matchNone
}

// sortByTitle puts series in the order of their displayed titles, natural
// and ignoring case. The index keeps its series in this order, so a series
// list sorted by title, the extension's default, needn't sort at all: at
// 2000 series sorting took 4.5 ms a request on a desktop CPU.
func sortByTitle(list []*Series) {
	slices.SortStableFunc(list, func(a, b *Series) int { return naturalCompare(a.Meta.Title, b.Meta.Title) })
}

// sortSeries sorts by the extension's "sort" parameter: metadata.titleSort
// (or relevance, sent with a search; shelf doesn't rank matches, so also by
// title), createdDate, lastModifiedDate (also what its Latest sends), random.
// list must be in title order (see sortByTitle), as the index's series are.
func sortSeries(list []*Series, sortParam string) {
	field, dir, _ := strings.Cut(sortParam, ",")
	desc := dir == "desc"
	var cmp func(a, b *Series) int
	switch field {
	case "createdDate":
		cmp = func(a, b *Series) int { return a.Created.Compare(b.Created) }
	case "lastModifiedDate":
		cmp = func(a, b *Series) int { return a.Modified.Compare(b.Modified) }
	case "random":
		// Same order for 10 minutes, so paging through results stays consistent.
		seed := uint64(time.Now().Unix() / 600)
		rng := rand.New(rand.NewPCG(seed, seed))
		rng.Shuffle(len(list), func(i, j int) { list[i], list[j] = list[j], list[i] })
		return
	default: // "metadata.titleSort", "relevance", or none: by displayed title
		if desc {
			// Reversed, but series with the same title stay in their order,
			// as a stable sort would leave them.
			slices.Reverse(list)
			for i := 0; i < len(list); {
				j := i + 1
				for j < len(list) && list[j].Meta.Title == list[i].Meta.Title {
					j++
				}
				slices.Reverse(list[i:j])
				i = j
			}
		}
		return
	}
	// Ties stay in list order, as with slices.SortStableFunc, whose in-place
	// merging was slower, the more so for some orders of the list (at 2000
	// series in title order, 0.85 ms a request against 0.56 ms).
	type at struct {
		s *Series
		i int
	}
	l := make([]at, len(list))
	for i, s := range list {
		l[i] = at{s, i}
	}
	slices.SortFunc(l, func(a, b at) int {
		c := cmp(a.s, b.s)
		if desc {
			c = -c
		}
		if c == 0 {
			c = a.i - b.i
		}
		return c
	})
	for i := range l {
		list[i] = l[i].s
	}
}

func (s *server) series(w http.ResponseWriter, r *http.Request) *Series {
	se := s.cat.current().seriesByID[r.PathValue("id")]
	if se == nil {
		http.NotFound(w, r)
	}
	return se
}

func (s *server) book(w http.ResponseWriter, r *http.Request) *Book {
	b := s.cat.current().booksByID[r.PathValue("id")]
	if b == nil {
		http.NotFound(w, r)
	}
	return b
}

func (s *server) seriesDetail(w http.ResponseWriter, r *http.Request) {
	s.cat.noteRequest(true)
	if se := s.series(w, r); se != nil {
		writeJSON(w, toSeriesDTO(se))
	}
}

func (s *server) seriesBooks(w http.ResponseWriter, r *http.Request) {
	s.cat.noteRequest(true)
	se := s.series(w, r)
	if se == nil {
		return
	}
	chapters := s.cat.chapters(se)
	// Newest first, like Mihon's local source: the extension sorts by number
	// with a stable sort, so chapters sharing a number (or without one) keep
	// this order.
	out := make([]bookDTO, len(chapters))
	for i, ch := range chapters {
		out[len(out)-1-i] = toBookDTO(ch)
	}
	writeJSON(w, paginate(out, 0, 0)) // always unpaged
}

func (s *server) bookDetail(w http.ResponseWriter, r *http.Request) {
	b := s.book(w, r)
	if b == nil {
		return
	}
	// Numbering depends on the whole series, so build its chapter list.
	for _, ch := range s.cat.chapters(b.Series) {
		if ch.Book == b {
			writeJSON(w, toBookDTO(ch))
			return
		}
	}
	http.NotFound(w, r)
}

func (s *server) bookPages(w http.ResponseWriter, r *http.Request) {
	b := s.book(w, r)
	if b == nil {
		return
	}
	pages, err := s.cat.pagesFor(b)
	if err != nil {
		log.Printf("ERROR: listing pages of %s: %v", b.Path, err)
		http.Error(w, "cannot read chapter", http.StatusInternalServerError)
		return
	}
	out := make([]pageDTO, len(pages))
	for i, p := range pages {
		out[i] = pageDTO{Number: i + 1, FileName: p.name, MediaType: p.mediaType}
	}
	writeJSON(w, out)
}

func (s *server) bookPage(w http.ResponseWriter, r *http.Request) {
	b := s.book(w, r)
	if b == nil {
		return
	}
	n, err := strconv.Atoi(r.PathValue("n"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	s.servePage(w, r, b, n)
}

func (s *server) bookThumbnail(w http.ResponseWriter, r *http.Request) {
	if b := s.book(w, r); b != nil {
		s.serveOpened(w, r, b, 1, func() (*openedPage, error) { return s.cat.firstPage(b) })
	}
}

func (s *server) seriesThumbnail(w http.ResponseWriter, r *http.Request) {
	se := s.series(w, r)
	if se == nil {
		return
	}
	cover, err := s.cat.seriesCover(se)
	switch {
	case errors.Is(err, errNoPage):
		http.NotFound(w, r)
	case err != nil:
		log.Printf("ERROR: cover for series %q: %v", se.Name, err)
		http.Error(w, "cannot read cover", http.StatusInternalServerError)
	case cover != "":
		f, err := os.Open(cover)
		if err != nil {
			http.Error(w, "cannot read cover", http.StatusInternalServerError)
			return
		}
		defer f.Close()
		fi, err := f.Stat()
		if err != nil {
			http.Error(w, "cannot read cover", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", coverMediaType(cover, filepath.Base(cover)))
		w.Header().Set("Cache-Control", "private, max-age=3600")
		http.ServeContent(w, r, filepath.Base(cover), fi.ModTime(), f)
	default: // copies disabled or failed: serve the first page directly
		b := se.Books[0]
		s.serveOpened(w, r, b, 1, func() (*openedPage, error) { return s.cat.firstPage(b) })
	}
}

func (s *server) servePage(w http.ResponseWriter, r *http.Request, b *Book, n int) {
	s.serveOpened(w, r, b, n, func() (*openedPage, error) { return s.cat.openPage(b, n) })
}

// serveOpened sends page n of b, as opened by open.
func (s *server) serveOpened(w http.ResponseWriter, r *http.Request, b *Book, n int, open func() (*openedPage, error)) {
	p, err := open()
	if errors.Is(err, errNoPage) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		log.Printf("ERROR: reading page %d of %s: %v", n, b.Path, err)
		http.Error(w, "cannot read page", http.StatusInternalServerError)
		return
	}
	defer p.Close()

	w.Header().Set("Content-Type", p.mediaType)
	w.Header().Set("Cache-Control", "private, max-age=3600")
	if p.seeker != nil {
		http.ServeContent(w, r, p.name, p.modTime, p.seeker)
		return
	}
	if p.size >= 0 { // else unknown (a RAR entry can leave it out)
		w.Header().Set("Content-Length", strconv.FormatInt(p.size, 10))
	}
	if !p.modTime.IsZero() {
		w.Header().Set("Last-Modified", p.modTime.UTC().Format(http.TimeFormat))
	}
	if r.Method == http.MethodHead {
		return
	}
	if _, err := io.Copy(w, p); err != nil {
		log.Printf("WARN: sending page %d of %s: %v", n, b.Path, err)
	}
}
