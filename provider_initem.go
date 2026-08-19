package main

// initem (api.initem.ws) resolver — the clean, browserless source.
//
// The habster/KinoSave page offers several balancers for a title; initem is the
// one that hands the HLS master URL back in plain JSON inside its embed page, so
// no browser is needed to run its JS. Even better:
//   - It accepts an IMDb id directly (/embed/imdb/tt…), which is exactly what our
//     TMDB catalog gives us via external_ids — no Kinopoisk mapping required.
//   - The resulting master.m3u8 (on the interkh.com CDN) is served with NO
//     Origin/Referer gate — the auth token is already in the URL query — so the
//     HLS proxy only needs to add CORS.
//
// Embed shapes (inside <script data-name="mk"> makePlayer({...}) </script>):
//   movie:   makePlayer({ source: { hls: "…master.m3u8?…", … } })
//   series:  makePlayer({ playlist: { seasons: [ {season, episodes:[{episode, hls}] } ] } })
// The seasons array is valid JSON; only the outer object uses bare keys.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
)

// Credentials the KinoSave/habster front-end uses for initem. They are static
// per-site API params, overridable via env if they ever rotate.
func initemHost() string  { return firstNonEmpty(os.Getenv("INITEM_HOST"), "welcome-derry.ru") }
func initemToken() string { return firstNonEmpty(os.Getenv("INITEM_TOKEN"), "82d3a3f9e9c6d32195ef6eebf017666d") }

type initemProvider struct{}

func (p *initemProvider) Name() string { return "initem" }

// Matches both series (`"hls":"…"`) and movie (`hls: "…"`, bare key) forms.
var initemHLSRe = regexp.MustCompile(`"?hls"?\s*:\s*"([^"]+\.m3u8[^"]*)"`)

func (p *initemProvider) Resolve(ctx context.Context, m MediaMeta) (*Stream, error) {
	if m.IMDb == "" {
		return nil, errors.New("no imdb id for this title")
	}
	embedURL := fmt.Sprintf("https://api.initem.ws/embed/imdb/%s?host=%s&token=%s",
		m.IMDb, initemHost(), initemToken())

	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, embedURL, nil)
	req.Header.Set("User-Agent", browserUA)
	req.Header.Set("Referer", "https://habster.sbs/")
	resp, err := streamClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	// 422/429 = the source is rate-limiting our IP; report it plainly instead of
	// mislabelling it as "not available on this source".
	if resp.StatusCode == 422 || resp.StatusCode == http.StatusTooManyRequests {
		return nil, fmt.Errorf("источник временно заблокировал наш IP (%d) — включите VPN/смените IP или подождите", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	html := string(body)

	// Series: pick the requested (or first) season/episode, and hand back the
	// full seasons/episodes map so the frontend can build the picker.
	if seasons := initemParseSeasons(html); len(seasons) > 0 {
		hls, quality, audio := initemPick(seasons, m)
		if hls == "" {
			return nil, errors.New("episode not found on this source")
		}
		return &Stream{Manifest: hls, Quality: quality, Seasons: initemSeasonInfo(seasons), Audio: audio}, nil
	}

	// Movie (or single-source fallback): first hls in the document.
	if mm := initemHLSRe.FindStringSubmatch(html); mm != nil {
		return &Stream{Manifest: mm[1]}, nil
	}
	return nil, errors.New("title not available on this source")
}

// ---- series playlist parsing ----

type initemEpisode struct {
	Episode string `json:"episode"`
	HLS     string `json:"hls"`
	Audio   struct {
		Names []string `json:"names"`
	} `json:"audio"`
}

type initemSeason struct {
	Season   int             `json:"season"`
	Episodes []initemEpisode `json:"episodes"`
}

// initemParseSeasons extracts and decodes the seasons JSON array from the embed,
// or returns nil when there is no playlist (i.e. it's a movie).
func initemParseSeasons(html string) []initemSeason {
	arr := extractSeasonsJSON(html)
	if arr == "" {
		return nil
	}
	var seasons []initemSeason
	if err := json.Unmarshal([]byte(arr), &seasons); err != nil {
		return nil
	}
	return seasons
}

// initemSeasonInfo flattens the playlist into the season/episode map the picker
// needs (season number -> list of episode labels).
func initemSeasonInfo(seasons []initemSeason) []SeasonInfo {
	out := make([]SeasonInfo, 0, len(seasons))
	for _, s := range seasons {
		eps := make([]string, 0, len(s.Episodes))
		for _, e := range s.Episodes {
			eps = append(eps, e.Episode)
		}
		out = append(out, SeasonInfo{Season: s.Season, Episodes: eps})
	}
	return out
}

// initemPick returns the hls URL, a label, and the voiceover names for the
// requested season/episode, defaulting to the first episode of the lowest season.
func initemPick(seasons []initemSeason, m MediaMeta) (hls, quality string, audio []string) {
	wantS, wantE := m.Season, m.Episode
	pick := func(s initemSeason, e initemEpisode) (string, string, []string) {
		return e.HLS, fmt.Sprintf("S%02dE%s", s.Season, e.Episode), e.Audio.Names
	}
	// Requested season/episode.
	if wantS > 0 {
		for _, s := range seasons {
			if s.Season != wantS {
				continue
			}
			for _, e := range s.Episodes {
				if wantE <= 0 || episodeNum(e.Episode) == wantE {
					return pick(s, e)
				}
			}
		}
	}
	// Default: first episode of the lowest-numbered season (S1E1), since the
	// source lists seasons out of order.
	var best *initemSeason
	for i := range seasons {
		if len(seasons[i].Episodes) == 0 {
			continue
		}
		if best == nil || seasons[i].Season < best.Season {
			best = &seasons[i]
		}
	}
	if best != nil {
		return pick(*best, best.Episodes[0])
	}
	return "", "", nil
}

func episodeNum(s string) int {
	n, _ := strconv.Atoi(strings.TrimSpace(s))
	return n
}

// extractSeasonsJSON returns the balanced [...] array that follows a `seasons:`
// (or `"seasons":`) key in the embed, or "" if absent.
func extractSeasonsJSON(html string) string {
	idx := strings.Index(html, "seasons")
	for idx != -1 {
		// advance to the ':' then the opening '['
		j := idx + len("seasons")
		for j < len(html) && (html[j] == '"' || html[j] == ' ' || html[j] == ':' || html[j] == '\t') {
			j++
		}
		if j < len(html) && html[j] == '[' {
			if arr := balancedSlice(html, j, '[', ']'); arr != "" {
				return arr
			}
		}
		next := strings.Index(html[idx+1:], "seasons")
		if next == -1 {
			break
		}
		idx = idx + 1 + next
	}
	return ""
}

// balancedSlice returns s[start:end] spanning from the opening bracket at `start`
// to its matching close, respecting quoted strings and escapes.
func balancedSlice(s string, start int, open, close byte) string {
	depth, inStr, esc := 0, false, false
	for i := start; i < len(s); i++ {
		c := s[i]
		if inStr {
			switch {
			case esc:
				esc = false
			case c == '\\':
				esc = true
			case c == '"':
				inStr = false
			}
			continue
		}
		switch c {
		case '"':
			inStr = true
		case open:
			depth++
		case close:
			depth--
			if depth == 0 {
				return s[start : i+1]
			}
		}
	}
	return ""
}
