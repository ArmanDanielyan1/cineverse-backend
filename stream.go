package main

// Browserless streaming: resolve a movie/series to an .m3u8 without opening a
// real browser, and proxy that manifest (+ its segments) with the gating
// Origin/Referer injected server-side.
//
// This is the Go port + generalisation of the old play.py/proxy.py pair:
//   - play.py  used a VISIBLE Chrome to SNIFF the .m3u8 a player requested.
//   - proxy.py fetched manifests/segments with an injected Origin/Referer and
//              rewrote playlist child URIs to keep flowing through the proxy.
//
// Here the proxy is reproduced faithfully (handleHLS). The sniffing is replaced
// by per-source resolvers (Provider) that compute the .m3u8 directly — no
// browser, no click, all inside the backend.

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// browserUA is sent upstream so CDNs that sniff the User-Agent treat us like a
// real browser (matches the UA the old proxy.py used).
const browserUA = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/144.0.0.0 Safari/537.36"

// ---- DoH-capable HTTP client ---------------------------------------------
//
// Some streaming hosts don't resolve through the system resolver (the box's
// systemd-resolved returns NXDOMAIN for them) even though they are live — the
// user's Chrome reaches them via DNS-over-HTTPS. So our dialer falls back to
// Cloudflare DoH when the system resolver can't answer.

var (
	dohCache   = map[string]dohEntry{}
	dohCacheMu sync.Mutex
)

type dohEntry struct {
	ips    []string
	expiry time.Time
}

// dohLookup resolves host -> IPs via Cloudflare's JSON DoH endpoint (1.1.1.1 is
// an IP literal, so this needs no prior DNS itself). Results are cached briefly.
func dohLookup(ctx context.Context, host string) []string {
	dohCacheMu.Lock()
	if e, ok := dohCache[host]; ok && time.Now().Before(e.expiry) {
		dohCacheMu.Unlock()
		return e.ips
	}
	dohCacheMu.Unlock()

	var ips []string
	for _, typ := range []string{"A", "AAAA"} {
		u := "https://1.1.1.1/dns-query?name=" + url.QueryEscape(host) + "&type=" + typ
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			continue
		}
		req.Header.Set("Accept", "application/dns-json")
		resp, err := plainClient.Do(req)
		if err != nil {
			continue
		}
		var body struct {
			Answer []struct {
				Type int    `json:"type"`
				Data string `json:"data"`
			} `json:"Answer"`
		}
		json.NewDecoder(resp.Body).Decode(&body)
		resp.Body.Close()
		for _, a := range body.Answer {
			if a.Type == 1 || a.Type == 28 { // A or AAAA
				ips = append(ips, strings.TrimSuffix(a.Data, "."))
			}
		}
	}
	if len(ips) > 0 {
		dohCacheMu.Lock()
		dohCache[host] = dohEntry{ips: ips, expiry: time.Now().Add(5 * time.Minute)}
		dohCacheMu.Unlock()
	}
	return ips
}

// plainClient is used only for the DoH lookups themselves (no custom dialer, to
// avoid recursion) and for talking to 1.1.1.1.
var plainClient = &http.Client{Timeout: 8 * time.Second}

// streamClient is the workhorse for provider requests and the HLS proxy: system
// DNS first, DoH fallback, so hosts that only resolve via DoH still work. TLS
// SNI stays correct because the Transport layers TLS on top using the URL host.
var streamClient = &http.Client{
	Timeout: 30 * time.Second,
	Transport: &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			dialer := &net.Dialer{Timeout: 12 * time.Second}
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return dialer.DialContext(ctx, network, addr)
			}
			// If it's already an IP, dial straight away.
			if net.ParseIP(host) != nil {
				return dialer.DialContext(ctx, network, addr)
			}
			// Try the system resolver first.
			if ips, err := net.DefaultResolver.LookupHost(ctx, host); err == nil && len(ips) > 0 {
				if c, err := dialFirst(ctx, dialer, network, ips, port); err == nil {
					return c, nil
				}
			}
			// Fall back to DoH.
			if ips := dohLookup(ctx, host); len(ips) > 0 {
				if c, err := dialFirst(ctx, dialer, network, ips, port); err == nil {
					return c, nil
				}
			}
			return nil, fmt.Errorf("could not resolve %s (system + DoH)", host)
		},
		ForceAttemptHTTP2:   true,
		MaxIdleConns:        100,
		IdleConnTimeout:     90 * time.Second,
		TLSHandshakeTimeout: 12 * time.Second,
	},
}

// dialFirst tries each candidate IP in order, returning the first that connects.
func dialFirst(ctx context.Context, d *net.Dialer, network string, ips []string, port string) (net.Conn, error) {
	var lastErr error
	for _, ip := range ips {
		c, err := d.DialContext(ctx, network, net.JoinHostPort(ip, port))
		if err == nil {
			return c, nil
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("no candidate IPs")
	}
	return nil, lastErr
}

// ---- HLS proxy (port of proxy.py) ----------------------------------------

var uriAttr = regexp.MustCompile(`URI="([^"]+)"`)

// proxifyChild builds the local proxy URL for a child manifest/segment, carrying
// the gating origin/referer forward so every hop stays authenticated.
func proxifyChild(childAbs, origin, referer string) string {
	q := url.Values{}
	q.Set("u", childAbs)
	if origin != "" {
		q.Set("o", origin)
	}
	if referer != "" {
		q.Set("r", referer)
	}
	return "/api/hls?" + q.Encode()
}

// rewriteM3U8 rewrites every child URI in a playlist (variant streams, segments,
// and URI="..." attributes on EXT-X-KEY / EXT-X-MAP / EXT-X-MEDIA) so they keep
// flowing through this proxy with the same gating headers.
func rewriteM3U8(text, base, origin, referer string) string {
	baseURL, _ := url.Parse(base)
	resolve := func(ref string) string {
		if baseURL == nil {
			return ref
		}
		if r, err := url.Parse(strings.TrimSpace(ref)); err == nil {
			return baseURL.ResolveReference(r).String()
		}
		return ref
	}
	var out []string
	for _, line := range strings.Split(text, "\n") {
		s := strings.TrimSpace(line)
		if s != "" && !strings.HasPrefix(s, "#") {
			out = append(out, proxifyChild(resolve(s), origin, referer))
			continue
		}
		if strings.Contains(line, "URI=") {
			line = uriAttr.ReplaceAllStringFunc(line, func(m string) string {
				inner := uriAttr.FindStringSubmatch(m)[1]
				return `URI="` + proxifyChild(resolve(inner), origin, referer) + `"`
			})
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

// handleHLS is the local HLS proxy: fetch the target with an injected
// Origin/Referer + browser UA, rewrite playlists to keep children flowing
// through here, and add permissive CORS so our in-app hls.js player can consume
// it. GET /api/hls?u=<abs-url>&o=<origin>&r=<referer>
func handleHLS(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	if r.Method == http.MethodOptions {
		w.Header().Set("Access-Control-Allow-Methods", "GET, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "*")
		w.WriteHeader(http.StatusNoContent)
		return
	}

	q := r.URL.Query()
	target := q.Get("u")
	origin := q.Get("o")
	referer := q.Get("r")
	if target == "" {
		http.Error(w, "missing u", http.StatusBadRequest)
		return
	}

	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, target, nil)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	req.Header.Set("User-Agent", browserUA)
	req.Header.Set("Accept", "*/*")
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	if referer != "" {
		req.Header.Set("Referer", referer)
	}
	// Honour range requests so the player can seek.
	if rng := r.Header.Get("Range"); rng != "" {
		req.Header.Set("Range", rng)
	}

	resp, err := streamClient.Do(req)
	if err != nil {
		http.Error(w, "upstream: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	ctype := resp.Header.Get("Content-Type")
	// A playlist is detected by extension, content-type, or (below) magic bytes.
	looksM3U8 := strings.Contains(strings.ToLower(ctype), "mpegurl") ||
		strings.HasSuffix(strings.ToLower(strings.Split(target, "?")[0]), ".m3u8")

	// Peek the first bytes so we can also catch manifests served with a generic
	// content-type and no .m3u8 extension — without buffering whole segments.
	br := bufio.NewReader(resp.Body)
	if !looksM3U8 {
		if head, _ := br.Peek(7); strings.HasPrefix(string(head), "#EXTM3U") {
			looksM3U8 = true
		}
	}

	if looksM3U8 {
		body, _ := io.ReadAll(br)
		data := rewriteM3U8(string(body), target, origin, referer)
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		w.WriteHeader(resp.StatusCode)
		w.Write([]byte(data))
		return
	}

	// Binary passthrough (segments, keys) — stream it, don't buffer.
	if ctype != "" {
		w.Header().Set("Content-Type", ctype)
	}
	for _, h := range []string{"Content-Length", "Content-Range", "Accept-Ranges", "Cache-Control"} {
		if v := resp.Header.Get(h); v != "" {
			w.Header().Set(h, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	io.Copy(w, br)
}

// ---- Providers ------------------------------------------------------------

// MediaMeta is everything a resolver might need to find a title on a source.
type MediaMeta struct {
	TMDBID  int
	Type    string // "movie" | "tv"
	IMDb    string // e.g. tt0903747
	Title   string
	Year    string
	Season  int
	Episode int
}

// Stream is a resolved playable manifest plus the headers that gate it.
type Stream struct {
	Manifest string       // absolute upstream .m3u8 URL
	Origin   string       // Origin header the CDN requires (may be empty)
	Referer  string       // Referer header the CDN requires (may be empty)
	Quality  string       // optional label, e.g. "S01E1"
	Seasons  []SeasonInfo // available seasons/episodes (series only), for the picker
	Audio    []string     // human voiceover/dub names, indexed to the HLS audio tracks
}

// SeasonInfo lists which episodes a source actually has for a season.
type SeasonInfo struct {
	Season   int      `json:"season"`
	Episodes []string `json:"episodes"`
}

// Provider resolves a MediaMeta to a playable Stream without a browser.
type Provider interface {
	Name() string
	Resolve(ctx context.Context, m MediaMeta) (*Stream, error)
}

// providers is the ordered resolver chain; the first success wins.
//   - initem:  browserless, returns HLS in plain JSON, accepts imdb ids. Primary.
//   - vkvideo: obfuscated client JS — not viable in pure Go (see provider file).
var providers = []Provider{
	&initemProvider{},
}

// ---- TMDB external ids (bridge from our catalog to source ids) ------------

type externalIDs struct {
	IMDb string `json:"imdb_id"`
}

func fetchExternalIDs(mediaType, id string) (externalIDs, error) {
	var out externalIDs
	err := tmdbGet(mediaType+"/"+id+"/external_ids", url.Values{}, &out)
	return out, err
}

// ---- /api/stream ----------------------------------------------------------

type streamResponse struct {
	Manifest string       `json:"manifest"`           // /api/hls?... — feed straight to hls.js
	Provider string       `json:"provider,omitempty"` // which source resolved it
	Title    string       `json:"title,omitempty"`
	IMDb     string       `json:"imdb,omitempty"`
	Quality  string       `json:"quality,omitempty"`
	Seasons  []SeasonInfo `json:"seasons,omitempty"` // for the season/episode picker
	Audio    []string     `json:"audio,omitempty"`   // voiceover names for the audio picker
}

// GET /api/stream?id=<tmdb>&type=tv|movie&season=&episode=
//
// Resolves the title to a playable manifest with no browser, and returns a
// proxied /api/hls URL our in-app player can load directly.
//
// Testing shortcut: /api/stream?m3u8=<url>&o=<origin>&r=<referer> skips the
// providers and just wraps a manifest you already have (the old --direct mode).
func handleStream(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()

	// --direct equivalent: wrap a known manifest for immediate playback.
	if direct := q.Get("m3u8"); direct != "" {
		writeJSON(w, http.StatusOK, streamResponse{
			Manifest: proxifyChild(direct, q.Get("o"), q.Get("r")),
			Provider: "direct",
		})
		return
	}

	id := strings.TrimSpace(q.Get("id"))
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "missing id"})
		return
	}
	mediaType := q.Get("type")
	if mediaType != "movie" {
		mediaType = "tv"
	}
	season, _ := strconv.Atoi(q.Get("season"))
	episode, _ := strconv.Atoi(q.Get("episode"))

	// Bridge: TMDB id -> imdb_id (+ title/year) so sources can be searched.
	ext, err := fetchExternalIDs(mediaType, id)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "external_ids: " + err.Error()})
		return
	}
	meta := MediaMeta{Type: mediaType, IMDb: ext.IMDb, Season: season, Episode: episode}
	if n, ok := atoi(id); ok {
		meta.TMDBID = n
	}
	if mediaType == "tv" {
		if s, e := fetchTV(id); e == nil {
			meta.Title, meta.Year = s.Title, s.Year
		}
	}

	// Try each provider in order.
	var lastErr error
	for _, p := range providers {
		st, err := p.Resolve(r.Context(), meta)
		if err != nil {
			lastErr = fmt.Errorf("%s: %w", p.Name(), err)
			continue
		}
		writeJSON(w, http.StatusOK, streamResponse{
			Manifest: proxifyChild(st.Manifest, st.Origin, st.Referer),
			Provider: p.Name(),
			Title:    meta.Title,
			IMDb:     meta.IMDb,
			Quality:  st.Quality,
			Seasons:  st.Seasons,
			Audio:    st.Audio,
		})
		return
	}
	msg := "no source could resolve this title"
	if lastErr != nil {
		msg = lastErr.Error()
	}
	writeJSON(w, http.StatusNotFound, map[string]string{"error": msg})
}
