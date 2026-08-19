package main

import (
	"bufio"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ---- tiny .env loader (no external dependency) ----

func loadEnv(path string) {
	f, err := os.Open(path)
	if err != nil {
		return // .env is optional; real env vars may already be set
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		val = strings.Trim(strings.TrimSpace(val), `"'`)
		if _, exists := os.LookupEnv(key); !exists {
			os.Setenv(key, val)
		}
	}
}

// ---- TMDB shapes (only the fields we need) ----

type tmdbGenre struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

type tmdbVideo struct {
	Key      string `json:"key"`
	Site     string `json:"site"`
	Type     string `json:"type"`
	Official bool   `json:"official"`
	Lang     string `json:"iso_639_1"`
}

type tmdbTV struct {
	ID           int         `json:"id"`
	Name         string      `json:"name"`
	Overview     string      `json:"overview"`
	PosterPath   string      `json:"poster_path"`
	BackdropPath string      `json:"backdrop_path"`
	VoteAverage  float64     `json:"vote_average"`
	FirstAirDate string      `json:"first_air_date"`
	Genres       []tmdbGenre `json:"genres"`
	Videos       struct {
		Results []tmdbVideo `json:"results"`
	} `json:"videos"`
}

type tmdbListItem struct {
	ID           int     `json:"id"`
	Name         string  `json:"name"`
	Overview     string  `json:"overview"`
	PosterPath   string  `json:"poster_path"`
	BackdropPath string  `json:"backdrop_path"`
	VoteAverage  float64 `json:"vote_average"`
	VoteCount    int     `json:"vote_count"`
	Popularity   float64 `json:"popularity"`
	FirstAirDate string  `json:"first_air_date"`
	GenreIDs     []int   `json:"genre_ids"`
}

type tmdbListResp struct {
	Page         int            `json:"page"`
	TotalPages   int            `json:"total_pages"`
	TotalResults int            `json:"total_results"`
	Results      []tmdbListItem `json:"results"`
}

// tmdbPerson is one hit from TMDB's person search.
type tmdbPerson struct {
	ID         int     `json:"id"`
	Name       string  `json:"name"`
	Popularity float64 `json:"popularity"`
}

type tmdbPersonSearch struct {
	Results []tmdbPerson `json:"results"`
}

// tmdbCastCredit is one TV show in an actor's filmography. It embeds the list
// item shape and adds episode_count — how many episodes the actor appeared in,
// our best signal for a real role versus a one-off talk-show cameo.
type tmdbCastCredit struct {
	tmdbListItem
	EpisodeCount int `json:"episode_count"`
}

type tmdbTVCredits struct {
	Cast []tmdbCastCredit `json:"cast"`
}

// Series is the clean shape our frontend consumes.
type Series struct {
	ID       int      `json:"id"`
	Title    string   `json:"title"`
	Overview string   `json:"overview"`
	Poster   string   `json:"poster"`
	Backdrop string   `json:"backdrop"`
	Rating   float64  `json:"rating"`
	Year     string   `json:"year"`
	Genres   []string `json:"genres"`
	Trailer  string   `json:"trailer,omitempty"` // YouTube key of the best trailer, if any
	Matched  int      `json:"matched,omitempty"` // how many of the selected genres matched (suggestions only)

	genreIDs []int // internal: raw TMDB genre ids, used to rank partial matches
}

type listResult struct {
	Page          int      `json:"page"`
	TotalPages    int      `json:"total_pages"`
	Results       []Series `json:"results"`
	Suggestions   []Series `json:"suggestions,omitempty"`    // partial genre matches ("могут подойти")
	SelectedGenre int      `json:"selected_genres,omitempty"` // how many genres the user picked
	Actor         string   `json:"actor,omitempty"`           // resolved actor name (actor search only)
}

const tmdbImg = "https://image.tmdb.org/t/p/"

var httpClient = &http.Client{Timeout: 10 * time.Second}

func imgURL(path, size string) string {
	if path == "" {
		return ""
	}
	return tmdbImg + size + path
}

func yearOf(date string) string {
	if len(date) >= 4 {
		return date[:4]
	}
	return ""
}

// tmdbGet builds a TMDB URL for the given path with our key + language and the
// caller's extra query params, then decodes the JSON body into out.
func tmdbGet(path string, params url.Values, out any) error {
	params.Set("api_key", os.Getenv("TMDB_API_KEY"))
	params.Set("language", "ru-RU")
	full := "https://api.themoviedb.org/3/" + path + "?" + params.Encode()
	resp, err := httpClient.Get(full)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return &httpError{resp.StatusCode, string(body)}
	}
	return json.Unmarshal(body, out)
}

// fetchTV pulls one TV show (full detail + videos) from TMDB.
func fetchTV(id string) (*Series, error) {
	p := url.Values{}
	p.Set("append_to_response", "videos")
	p.Set("include_video_language", "ru,en") // widen so trailers aren't empty
	var t tmdbTV
	if err := tmdbGet("tv/"+id, p, &t); err != nil {
		return nil, err
	}
	genres := make([]string, 0, len(t.Genres))
	for _, g := range t.Genres {
		genres = append(genres, g.Name)
	}
	return &Series{
		ID:       t.ID,
		Title:    t.Name,
		Overview: t.Overview,
		Poster:   imgURL(t.PosterPath, "w500"),
		Backdrop: imgURL(t.BackdropPath, "w1280"),
		Rating:   t.VoteAverage,
		Year:     yearOf(t.FirstAirDate),
		Genres:   genres,
		Trailer:  pickTrailer(t.Videos.Results),
	}, nil
}

// pickTrailer chooses the best YouTube trailer key: a Russian official trailer
// first, then English, then any trailer, then any teaser as a last resort.
func pickTrailer(vids []tmdbVideo) string {
	isTrailer := func(v tmdbVideo) bool { return v.Site == "YouTube" && v.Type == "Trailer" }
	isTeaser := func(v tmdbVideo) bool { return v.Site == "YouTube" && v.Type == "Teaser" }

	// Ordered preferences; first match wins.
	prefs := []func(tmdbVideo) bool{
		func(v tmdbVideo) bool { return isTrailer(v) && v.Official && v.Lang == "ru" },
		func(v tmdbVideo) bool { return isTrailer(v) && v.Lang == "ru" },
		func(v tmdbVideo) bool { return isTrailer(v) && v.Official && v.Lang == "en" },
		func(v tmdbVideo) bool { return isTrailer(v) && v.Lang == "en" },
		isTrailer,
		isTeaser,
	}
	for _, ok := range prefs {
		for _, v := range vids {
			if ok(v) {
				return v.Key
			}
		}
	}
	return ""
}

// fetchList pulls a paginated list (discover/search) and maps it to Series.
func fetchList(path string, params url.Values) (*listResult, error) {
	var r tmdbListResp
	if err := tmdbGet(path, params, &r); err != nil {
		return nil, err
	}
	out := make([]Series, 0, len(r.Results))
	for _, it := range r.Results {
		if it.PosterPath == "" {
			continue // skip entries with no artwork — they look broken in the grid
		}
		out = append(out, Series{
			ID:       it.ID,
			Title:    it.Name,
			Overview: it.Overview,
			Poster:   imgURL(it.PosterPath, "w500"),
			Backdrop: imgURL(it.BackdropPath, "w1280"),
			Rating:   it.VoteAverage,
			Year:     yearOf(it.FirstAirDate),
			genreIDs: it.GenreIDs,
		})
	}
	return &listResult{Page: r.Page, TotalPages: r.TotalPages, Results: out}, nil
}

type httpError struct {
	code int
	body string
}

func (e *httpError) Error() string { return e.body }

// ---- HTTP layer ----

func withCORS(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		h(w, r)
	}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// GET /api/series/{id} — full detail for one series.
func handleSeries(w http.ResponseWriter, r *http.Request) {
	id := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/series"), "/")
	if id == "" {
		id = "1396" // Breaking Bad fallback
	}
	s, err := fetchTV(id)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "could not fetch series: " + err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, s)
}

// GET /api/discover?genre=&country=&sort=&page=  — the main catalog.
//
// `genre` may be a comma-separated list of ids. The main results require ALL of
// them (AND). When 2+ genres are selected we also return `suggestions`: shows
// that match SOME but not all of the picked genres ("могут подойти"), ranked by
// how many matched.
func handleDiscover(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()

	// Parse the selected genre ids.
	var ids []string
	for _, part := range strings.Split(q.Get("genre"), ",") {
		if p := strings.TrimSpace(part); p != "" {
			ids = append(ids, p)
		}
	}

	// Shared base params (page, sort, country, vote floor).
	base := func() url.Values {
		p := url.Values{}
		p.Set("include_adult", "false")
		p.Set("page", firstNonEmpty(q.Get("page"), "1"))
		p.Set("sort_by", firstNonEmpty(q.Get("sort"), "popularity.desc"))
		p.Set("vote_count.gte", "50")
		if c := q.Get("country"); c != "" {
			p.Set("with_origin_country", c)
		}
		if y := q.Get("year"); y != "" {
			p.Set("first_air_date_year", y)
		}
		return p
	}

	// Main results: every selected genre must be present (comma = AND).
	exactParams := base()
	if len(ids) > 0 {
		exactParams.Set("with_genres", strings.Join(ids, ","))
	}
	res, err := fetchList("discover/tv", exactParams)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	res.SelectedGenre = len(ids)

	// Suggestions ("могут подойти"): shows that match SOME but not all of the
	// selected genres, ranked so the highest overlap comes first.
	//
	// We descend tier by tier — first every combination of (N-1) genres (AND),
	// then (N-2), and so on. Querying each subset with AND guarantees we surface
	// the best-overlap shows even when they are less popular than a 2-match hit,
	// which a single popularity-sorted OR page would miss.
	if len(ids) >= 2 {
		selected := map[int]bool{}
		for _, s := range ids {
			if n, ok := atoi(s); ok {
				selected[n] = true
			}
		}
		seen := map[int]bool{}
		for _, s := range res.Results {
			seen[s.ID] = true // already in the exact block
		}

		const maxQueries = 24 // safety cap so many genres can't explode fan-out
		const enough = 30     // stop once we have plenty of high-tier matches
		queries := 0
		var sug []Series

		for k := len(ids) - 1; k >= 1 && queries < maxQueries && len(sug) < enough; k-- {
			combos := combinations(ids, k)

			// Run this tier's subset queries concurrently.
			paramsList := make([]url.Values, 0, len(combos))
			for _, combo := range combos {
				if queries >= maxQueries {
					break
				}
				p := base()
				p.Set("with_genres", strings.Join(combo, ",")) // AND of k genres
				paramsList = append(paramsList, p)
				queries++
			}
			tiers := fetchListConcurrent(paramsList)

			for _, items := range tiers {
				for _, s := range items {
					if seen[s.ID] {
						continue
					}
					seen[s.ID] = true
					s.Matched = countMatch(s.genreIDs, selected)
					if s.Matched >= 1 && s.Matched < len(ids) {
						sug = append(sug, s)
					}
				}
			}
		}

		// Rank: most matched genres first, then higher rating.
		sort.SliceStable(sug, func(i, j int) bool {
			if sug[i].Matched != sug[j].Matched {
				return sug[i].Matched > sug[j].Matched
			}
			return sug[i].Rating > sug[j].Rating
		})
		if len(sug) > 40 {
			sug = sug[:40]
		}
		res.Suggestions = sug
	}

	writeJSON(w, http.StatusOK, res)
}

// combinations returns every subset of `items` of exactly size k.
func combinations(items []string, k int) [][]string {
	var out [][]string
	n := len(items)
	if k <= 0 || k > n {
		return out
	}
	idx := make([]int, k)
	for i := range idx {
		idx[i] = i
	}
	for {
		combo := make([]string, k)
		for i, v := range idx {
			combo[i] = items[v]
		}
		out = append(out, combo)
		// advance to the next combination (lexicographic)
		i := k - 1
		for i >= 0 && idx[i] == n-k+i {
			i--
		}
		if i < 0 {
			break
		}
		idx[i]++
		for j := i + 1; j < k; j++ {
			idx[j] = idx[j-1] + 1
		}
	}
	return out
}

// countMatch counts how many of a show's genres are in the selected set.
func countMatch(genreIDs []int, selected map[int]bool) int {
	m := 0
	for _, g := range genreIDs {
		if selected[g] {
			m++
		}
	}
	return m
}

// fetchListConcurrent runs several discover queries in parallel, returning each
// query's results in the same order as the input params.
func fetchListConcurrent(paramsList []url.Values) [][]Series {
	results := make([][]Series, len(paramsList))
	var wg sync.WaitGroup
	for i, p := range paramsList {
		wg.Add(1)
		go func(i int, p url.Values) {
			defer wg.Done()
			if r, err := fetchList("discover/tv", p); err == nil {
				results[i] = r.Results
			}
		}(i, p)
	}
	wg.Wait()
	return results
}

func atoi(s string) (int, bool) {
	n := 0
	for _, c := range s {
		if c < '0' || c > '9' {
			return 0, false
		}
		n = n*10 + int(c-'0')
	}
	return n, len(s) > 0
}

// GET /api/search?q=&page= — search by title.
func handleSearch(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	query := strings.TrimSpace(q.Get("q"))
	if query == "" {
		writeJSON(w, http.StatusOK, listResult{Page: 1, Results: []Series{}})
		return
	}
	p := url.Values{}
	p.Set("query", query)
	p.Set("include_adult", "false")
	p.Set("page", firstNonEmpty(q.Get("page"), "1"))
	res, err := fetchList("search/tv", p)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// GET /api/search/actor?q= — series featuring a given actor.
//
// We resolve the name to a person via TMDB's person search (results come back
// ranked by popularity, so on same-name collisions we take the most popular
// match), then map that person's TV cast credits into our Series shape.
func handleSearchActor(w http.ResponseWriter, r *http.Request) {
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	if query == "" {
		writeJSON(w, http.StatusOK, listResult{Page: 1, Results: []Series{}})
		return
	}

	// 1. Resolve the name to a person (most popular match wins).
	pp := url.Values{}
	pp.Set("query", query)
	pp.Set("include_adult", "false")
	var ps tmdbPersonSearch
	if err := tmdbGet("search/person", pp, &ps); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	if len(ps.Results) == 0 {
		writeJSON(w, http.StatusOK, listResult{Page: 1, Results: []Series{}})
		return
	}
	best := ps.Results[0]
	for _, p := range ps.Results {
		if p.Popularity > best.Popularity {
			best = p
		}
	}

	// 2. Pull that person's TV credits and map the cast to Series.
	var cr tmdbTVCredits
	if err := tmdbGet("person/"+strconv.Itoa(best.ID)+"/tv_credits", url.Values{}, &cr); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	// Rank by episodes the actor appeared in (real roles over one-off cameos),
	// then popularity as a tie-breaker so recognisable shows come first.
	sort.SliceStable(cr.Cast, func(i, j int) bool {
		if cr.Cast[i].EpisodeCount != cr.Cast[j].EpisodeCount {
			return cr.Cast[i].EpisodeCount > cr.Cast[j].EpisodeCount
		}
		return cr.Cast[i].Popularity > cr.Cast[j].Popularity
	})

	seen := map[int]bool{}
	out := make([]Series, 0, len(cr.Cast))
	for _, it := range cr.Cast {
		if it.PosterPath == "" || seen[it.ID] {
			continue // skip artwork-less entries and duplicate credits
		}
		seen[it.ID] = true
		out = append(out, Series{
			ID:       it.ID,
			Title:    it.Name,
			Overview: it.Overview,
			Poster:   imgURL(it.PosterPath, "w500"),
			Backdrop: imgURL(it.BackdropPath, "w1280"),
			Rating:   it.VoteAverage,
			Year:     yearOf(it.FirstAirDate),
			genreIDs: it.GenreIDs,
		})
	}

	writeJSON(w, http.StatusOK, listResult{Page: 1, TotalPages: 1, Results: out, Actor: best.Name})
}

// GET /api/genres — TV genre list for the filter dropdown.
func handleGenres(w http.ResponseWriter, r *http.Request) {
	var out struct {
		Genres []tmdbGenre `json:"genres"`
	}
	if err := tmdbGet("genre/tv/list", url.Values{}, &out); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, out.Genres)
}

func main() {
	loadEnv(".env")
	if os.Getenv("TMDB_API_KEY") == "" {
		log.Println("WARNING: TMDB_API_KEY is not set — requests to TMDB will fail")
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/api/series/", withCORS(handleSeries))
	mux.HandleFunc("/api/series", withCORS(handleSeries))
	mux.HandleFunc("/api/discover", withCORS(handleDiscover))
	mux.HandleFunc("/api/search/actor", withCORS(handleSearchActor))
	mux.HandleFunc("/api/search", withCORS(handleSearch))
	mux.HandleFunc("/api/genres", withCORS(handleGenres))
	mux.HandleFunc("/api/stream", withCORS(handleStream))
	mux.HandleFunc("/api/hls", handleHLS) // sets its own CORS + handles OPTIONS
	mux.HandleFunc("/health", withCORS(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	}))

	port := os.Getenv("PORT")
	if port == "" {
		port = "8090"
	}
	log.Printf("Cineverse backend listening on :%s", port)
	if err := http.ListenAndServe(":"+port, mux); err != nil {
		log.Fatal(err)
	}
}
