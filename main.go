package main

import (
	"context"
	"embed"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	utls "github.com/refraction-networking/utls"
)

//go:embed static
var staticFiles embed.FS

// ── Config ────────────────────────────────────────────────────────────────────

type Config struct {
	URL      string `json:"url"`
	Username string `json:"username,omitempty"`
	Password string `json:"password,omitempty"`
}

type ConfigResponse struct {
	URL         string `json:"url"`
	Username    string `json:"username,omitempty"`
	HasPassword bool   `json:"hasPassword"`
}

const cookieName = "opds_cfg"
const cookieMaxAge = 365 * 24 * 60 * 60

// ── OPDS XML structures ───────────────────────────────────────────────────────

type Feed struct {
	XMLName xml.Name `xml:"feed"`
	Title   string   `xml:"title"`
	Links   []Link   `xml:"link"`
	Entries []Entry  `xml:"entry"`
}

type Entry struct {
	Title      string     `xml:"title"`
	ID         string     `xml:"id"`
	Authors    []Author   `xml:"author"`
	Summary    string     `xml:"summary"`
	Content    *Content   `xml:"content"`
	Links      []Link     `xml:"link"`
	Categories []Category `xml:"category"`
	// Extra captures elements not mapped above, including Dublin Core
	// metadata (dc:language, dc:publisher, ...) regardless of the
	// namespace prefix the server happens to use.
	Extra []DCElement `xml:",any"`
}

// DCElement is a catch-all for unmapped child elements of an entry. It's
// matched by local name only (XMLName.Local), ignoring namespace, since
// servers vary between dc: and dcterms: prefixes for the same elements.
type DCElement struct {
	XMLName xml.Name
	Value   string `xml:",chardata"`
}

type Author struct {
	Name string `xml:"name"`
	URI  string `xml:"uri"`
}

// Category covers both OPDS genre tags and this server's series tagging
// convention: <category term="series" label="Series Name #3">.
type Category struct {
	Term  string `xml:"term,attr"`
	Label string `xml:"label,attr"`
}

type Content struct {
	Text string `xml:",chardata"`
	Type string `xml:"type,attr"`
}

type Link struct {
	Rel   string `xml:"rel,attr"`
	Href  string `xml:"href,attr"`
	Type  string `xml:"type,attr"`
	Title string `xml:"title,attr"`
}

// ── JSON response structures ──────────────────────────────────────────────────

type FeedResponse struct {
	Title     string     `json:"title"`
	Entries   []AnyEntry `json:"entries"`
	Links     NavLinks   `json:"links"`
	SearchURL string     `json:"searchUrl,omitempty"`
}

type AnyEntry struct {
	Kind     string       `json:"kind"` // "book" | "nav"
	Title    string       `json:"title"`
	Authors  []AuthorLink `json:"authors,omitempty"`
	Summary  string       `json:"summary,omitempty"`
	NavURL   string       `json:"navUrl,omitempty"`
	CoverURL string       `json:"coverUrl,omitempty"`
	ThumbURL string       `json:"thumbUrl,omitempty"`
	Files    []FileLink   `json:"files,omitempty"`
	// Language is the entry's dc:language/dcterms:language folded by
	// normalizeLanguage (e.g. "ru", "en"). Empty if the server gave none.
	Language    string `json:"language,omitempty"`
	Series      string `json:"series,omitempty"`
	SeriesIndex string `json:"seriesIndex,omitempty"`
	SeriesURL   string `json:"seriesUrl,omitempty"`
}

type AuthorLink struct {
	Name string `json:"name"`
	URL  string `json:"url,omitempty"`
}

type FileLink struct {
	URL    string `json:"url"`
	Type   string `json:"type"`
	Format string `json:"format"`
}

type NavLinks struct {
	Start string `json:"start,omitempty"`
	Up    string `json:"up,omitempty"`
	First string `json:"first,omitempty"`
	Next  string `json:"next,omitempty"`
	Prev  string `json:"prev,omitempty"`
}

// ── OpenSearch ────────────────────────────────────────────────────────────────

type OpenSearchDesc struct {
	XMLName xml.Name        `xml:"OpenSearchDescription"`
	URLs    []OpenSearchURL `xml:"Url"`
}

type OpenSearchURL struct {
	Type     string `xml:"type,attr"`
	Template string `xml:"template,attr"`
}

// ── HTTP client ───────────────────────────────────────────────────────────────

var httpClient = newHTTPClient()

// downloadClient has a much longer timeout to handle on-the-fly EPUB conversion
// on servers like flibusta.is which may take 1–3 minutes to produce a file.
var downloadClient = newHTTPClient()

func init() {
	downloadClient.Timeout = 10 * time.Minute
}

func newHTTPClient() *http.Client {
	return &http.Client{
		Timeout: 30 * time.Second,
		Transport: &http.Transport{
			DialTLSContext:        dialTLSBrowser,
			Proxy:                 http.ProxyFromEnvironment,
			MaxIdleConns:          100,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   20 * time.Second,
			ExpectContinueTimeout: 1 * time.Second,
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return fmt.Errorf("too many redirects")
			}
			if len(via) > 0 && req.URL.Host == via[0].URL.Host {
				if auth := via[0].Header.Get("Authorization"); auth != "" {
					req.Header.Set("Authorization", auth)
				}
			}
			return nil
		},
	}
}

// dialTLSBrowser creates a TLS connection with a Chrome-like fingerprint.
// Go's http.Transport with DialTLSContext doesn't auto-negotiate HTTP/2, so
// we strip h2 from ALPN to avoid a protocol mismatch when the server
// would otherwise accept h2 but we'd send HTTP/1.1 frames.
func dialTLSBrowser(ctx context.Context, network, addr string) (net.Conn, error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	tcp, err := (&net.Dialer{}).DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	cfg := &utls.Config{ServerName: host}

	// Use Chrome fingerprint with http/1.1-only ALPN.
	if spec, specErr := utls.UTLSIdToSpec(utls.HelloChrome_Auto); specErr == nil {
		for i := range spec.Extensions {
			if alpn, ok := spec.Extensions[i].(*utls.ALPNExtension); ok {
				alpn.AlpnProtocols = []string{"http/1.1"}
				break
			}
		}
		conn := utls.UClient(tcp, cfg, utls.HelloCustom)
		if applyErr := conn.ApplyPreset(&spec); applyErr == nil {
			if hsErr := conn.HandshakeContext(ctx); hsErr != nil {
				tcp.Close()
				return nil, hsErr
			}
			return conn, nil
		}
	}

	// Fallback: use Chrome_Auto without ALPN override.
	conn := utls.UClient(tcp, cfg, utls.HelloChrome_Auto)
	if err := conn.HandshakeContext(ctx); err != nil {
		tcp.Close()
		return nil, err
	}
	return conn, nil
}

// ── Main ──────────────────────────────────────────────────────────────────────

func main() {
	mux := http.NewServeMux()

	sub, err := fs.Sub(staticFiles, "static")
	if err != nil {
		log.Fatal(err)
	}
	mux.Handle("/static/", http.StripPrefix("/static/", http.FileServer(http.FS(sub))))

	mux.HandleFunc("/api/config", handleConfig)
	mux.HandleFunc("/api/feed", handleFeed)
	mux.HandleFunc("/api/proxy", handleProxy) // cover images (keeps ?url= form)
	mux.HandleFunc("/dl/", handleDownload)    // file downloads (clean path)
	mux.HandleFunc("/read/", servePage(sub, "reader.html"))
	mux.HandleFunc("/", serveIndex(sub))

	log.Println("Listening on :80")
	if err := http.ListenAndServe(":80", logRequests(mux)); err != nil {
		log.Fatal(err)
	}
}

func logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lw := &statusWriter{ResponseWriter: w, code: 200}
		next.ServeHTTP(lw, r)
		log.Printf("%s %s %d", r.Method, r.URL.RequestURI(), lw.code)
	})
}

type statusWriter struct {
	http.ResponseWriter
	code int
}

func (sw *statusWriter) WriteHeader(code int) {
	sw.code = code
	sw.ResponseWriter.WriteHeader(code)
}

func serveIndex(sub fs.FS) http.HandlerFunc {
	return servePage(sub, "index.html")
}

func servePage(sub fs.FS, name string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		data, err := fs.ReadFile(sub, name)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(data)
	}
}

// ── Config handler ────────────────────────────────────────────────────────────

func getConfig(r *http.Request) *Config {
	cookie, err := r.Cookie(cookieName)
	if err != nil {
		return nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(cookie.Value)
	if err != nil {
		return nil
	}
	var cfg Config
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil
	}
	return &cfg
}

func handleConfig(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	switch r.Method {
	case http.MethodGet:
		cfg := getConfig(r)
		if cfg == nil {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		json.NewEncoder(w).Encode(ConfigResponse{
			URL:         cfg.URL,
			Username:    cfg.Username,
			HasPassword: cfg.Password != "",
		})

	case http.MethodPost:
		var cfg Config
		if err := json.NewDecoder(r.Body).Decode(&cfg); err != nil {
			http.Error(w, "invalid JSON", http.StatusBadRequest)
			return
		}
		cfg.URL = strings.TrimRight(strings.TrimSpace(cfg.URL), "/")
		if cfg.URL == "" {
			http.Error(w, `{"error":"url required"}`, http.StatusBadRequest)
			return
		}
		// Validate URL scheme
		if u, err := url.Parse(cfg.URL); err != nil || (u.Scheme != "http" && u.Scheme != "https") {
			http.Error(w, `{"error":"url must start with http:// or https://"}`, http.StatusBadRequest)
			return
		}
		// The browser never sees the stored password, so a blank field for
		// the same server and user means "unchanged", as the form says.
		if old := getConfig(r); cfg.Password == "" && old != nil && old.URL == cfg.URL && old.Username == cfg.Username {
			cfg.Password = old.Password
		}
		raw, _ := json.Marshal(cfg)
		encoded := base64.RawURLEncoding.EncodeToString(raw)
		http.SetCookie(w, &http.Cookie{
			Name:     cookieName,
			Value:    encoded,
			MaxAge:   cookieMaxAge,
			Path:     "/",
			HttpOnly: true,
			SameSite: http.SameSiteLaxMode,
		})
		w.WriteHeader(http.StatusNoContent)

	case http.MethodDelete:
		http.SetCookie(w, &http.Cookie{
			Name:   cookieName,
			Value:  "",
			MaxAge: -1,
			Path:   "/",
		})
		w.WriteHeader(http.StatusNoContent)

	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// ── Feed handler ──────────────────────────────────────────────────────────────

func handleFeed(w http.ResponseWriter, r *http.Request) {
	cfg := getConfig(r)
	if cfg == nil {
		w.Header().Set("Content-Type", "application/json")
		http.Error(w, `{"error":"not configured"}`, http.StatusUnauthorized)
		return
	}

	feedURL := r.URL.Query().Get("url")
	if feedURL == "" {
		feedURL = cfg.URL
	}

	// Validate URL
	if u, err := url.Parse(feedURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		http.Error(w, `{"error":"invalid url"}`, http.StatusBadRequest)
		return
	}

	// Ask the server to filter by language itself, so that navigation (letters,
	// authors, ...) is filtered too and not just the books we can see. OPDS has
	// no standard parameter for this; "lang" is what opds-ng understands, and
	// servers that don't know it ignore it or fail, hence the retry without.
	lang := r.URL.Query().Get("lang")
	langURL := withLang(feedURL, lang)
	feed, err := fetchFeed(cfg, langURL)
	var statusErr httpStatusError
	if langURL != feedURL && errors.As(err, &statusErr) && statusErr != http.StatusUnauthorized {
		langURL = feedURL
		feed, err = fetchFeed(cfg, feedURL)
	}
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		http.Error(w, fmt.Sprintf(`{"error":%q}`, err.Error()), http.StatusBadGateway)
		return
	}

	resp := buildResponse(feed, feedURL, cfg)
	if langURL != feedURL {
		resp.stripLang(lang)
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

// withLang adds lang to a feed URL, unless the URL already has a language of
// its own (a server's own link, or one the user configured), which wins.
func withLang(feedURL, lang string) string {
	u, err := url.Parse(feedURL)
	if err != nil || lang == "" || u.Query().Has("lang") {
		return feedURL
	}
	if u.RawQuery != "" {
		u.RawQuery += "&"
	}
	u.RawQuery += "lang=" + url.QueryEscape(lang)
	return u.String()
}

// withoutLang undoes withLang on a link the server sent back. It works on the
// raw string because search templates contain "{searchTerms}", which
// re-encoding the query would mangle.
func withoutLang(href, lang string) string {
	path, query, found := strings.Cut(href, "?")
	if !found {
		return href
	}
	var kept []string
	for _, part := range strings.Split(query, "&") {
		if v, ok := strings.CutPrefix(part, "lang="); ok {
			if v, err := url.QueryUnescape(v); err == nil && v == lang {
				continue
			}
		}
		kept = append(kept, part)
	}
	if len(kept) == 0 {
		return path
	}
	return path + "?" + strings.Join(kept, "&")
}

// stripLang removes the language we asked for from every link in the feed
// (opds-ng repeats it in all of them). The page adds the current one to each
// request, so a link that kept an old one would survive a filter change.
func (resp *FeedResponse) stripLang(lang string) {
	strip := func(hrefs ...*string) {
		for _, h := range hrefs {
			*h = withoutLang(*h, lang)
		}
	}
	strip(&resp.SearchURL, &resp.Links.Start, &resp.Links.Up, &resp.Links.First, &resp.Links.Next, &resp.Links.Prev)
	for i := range resp.Entries {
		e := &resp.Entries[i]
		strip(&e.NavURL, &e.SeriesURL)
		for j := range e.Authors {
			strip(&e.Authors[j].URL)
		}
	}
}

// httpStatusError is a feed response with an unexpected HTTP status.
type httpStatusError int

func (e httpStatusError) Error() string {
	switch int(e) {
	case http.StatusUnauthorized:
		return "authentication required (401)"
	case http.StatusForbidden:
		return "access denied (403)"
	}
	return fmt.Sprintf("server returned %d", int(e))
}

func fetchFeed(cfg *Config, feedURL string) (*Feed, error) {
	req, err := http.NewRequest("GET", feedURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/atom+xml, application/xml, text/xml, */*")
	req.Header.Set("User-Agent", "OPDS-Web-Client/1.0")
	if cfg.Username != "" {
		req.SetBasicAuth(cfg.Username, cfg.Password)
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("connection error: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, httpStatusError(resp.StatusCode)
	}

	var feed Feed
	dec := xml.NewDecoder(resp.Body)
	dec.Strict = false
	if err := dec.Decode(&feed); err != nil {
		return nil, fmt.Errorf("XML parse error: %w", err)
	}
	return &feed, nil
}

func buildResponse(feed *Feed, baseURL string, cfg *Config) FeedResponse {
	resp := FeedResponse{Title: feed.Title}

	for _, l := range feed.Links {
		href := resolveURL(baseURL, l.Href)
		switch l.Rel {
		case "start":
			resp.Links.Start = href
		case "up":
			resp.Links.Up = href
		case "first":
			resp.Links.First = href
		case "next":
			resp.Links.Next = href
		case "previous", "prev":
			resp.Links.Prev = href
		case "search":
			if strings.Contains(l.Type, "opensearchdescription") {
				// Resolve OpenSearch description to get the actual search URL template
				if tmpl := resolveOpenSearch(cfg, href, baseURL); tmpl != "" {
					resp.SearchURL = tmpl
				}
			}
		}
	}

	for _, e := range feed.Entries {
		resp.Entries = append(resp.Entries, buildEntry(e, baseURL, cfg.URL))
	}
	return resp
}

func buildEntry(e Entry, baseURL, rootURL string) AnyEntry {
	ae := AnyEntry{Title: e.Title}

	for _, a := range e.Authors {
		if a.Name != "" {
			al := AuthorLink{Name: a.Name}
			if a.URI != "" {
				al.URL = resolveURL(baseURL, a.URI)
			}
			ae.Authors = append(ae.Authors, al)
		}
	}

	// Summary: prefer content over summary, strip HTML
	if e.Content != nil && strings.TrimSpace(e.Content.Text) != "" {
		ae.Summary = stripHTML(e.Content.Text)
	} else if e.Summary != "" {
		ae.Summary = stripHTML(e.Summary)
	}

	ae.Language = normalizeLanguage(dcLanguage(e))

	if name, idx := seriesFromCategories(e.Categories); name != "" {
		ae.Series = name
		ae.SeriesIndex = idx
		ae.SeriesURL = seriesURL(rootURL, name)
	}

	isBook := false
	var navURL string

	for _, l := range e.Links {
		href := resolveURL(baseURL, l.Href)
		if href == "" {
			continue
		}
		rel := l.Rel
		switch {
		case rel == "http://opds-spec.org/image":
			ae.CoverURL = href
		case rel == "http://opds-spec.org/image/thumbnail":
			ae.ThumbURL = href
		case strings.HasPrefix(rel, "http://opds-spec.org/acquisition"):
			isBook = true
			ae.Files = append(ae.Files, FileLink{
				URL:    href,
				Type:   l.Type,
				Format: mimeToFormat(l.Type),
			})
		case !isBook && (rel == "subsection" || rel == "alternate" || strings.Contains(l.Type, "application/atom+xml")):
			if navURL == "" {
				navURL = href
			}
		}
	}

	if isBook {
		ae.Kind = "book"
	} else {
		ae.Kind = "nav"
		ae.NavURL = navURL
		// Fallback: first link
		if ae.NavURL == "" {
			for _, l := range e.Links {
				if href := resolveURL(baseURL, l.Href); href != "" {
					ae.NavURL = href
					break
				}
			}
		}
	}
	return ae
}

// resolveOpenSearch fetches the OpenSearch description and returns the search URL template.
func resolveOpenSearch(cfg *Config, descURL, baseURL string) string {
	req, err := http.NewRequest("GET", descURL, nil)
	if err != nil {
		return ""
	}
	req.Header.Set("User-Agent", "OPDS-Web-Client/1.0")
	if cfg.Username != "" {
		req.SetBasicAuth(cfg.Username, cfg.Password)
	}

	resp, err := httpClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		if resp != nil {
			resp.Body.Close()
		}
		return ""
	}
	defer resp.Body.Close()

	var desc OpenSearchDesc
	if err := xml.NewDecoder(resp.Body).Decode(&desc); err != nil {
		return ""
	}

	for _, u := range desc.URLs {
		if strings.Contains(u.Type, "atom+xml") || strings.Contains(u.Type, "opds") {
			return resolveURL(baseURL, u.Template)
		}
	}
	for _, u := range desc.URLs {
		if u.Template != "" {
			return resolveURL(baseURL, u.Template)
		}
	}
	return ""
}

// ── Proxy handlers ────────────────────────────────────────────────────────────

// handleProxy proxies cover images via ?url=<full-url> (kept for covers).
func handleProxy(w http.ResponseWriter, r *http.Request) {
	cfg := getConfig(r)
	if cfg == nil {
		http.Error(w, "not configured", http.StatusUnauthorized)
		return
	}
	targetURL := r.URL.Query().Get("url")
	if targetURL == "" {
		http.Error(w, "url required", http.StatusBadRequest)
		return
	}
	u, err := url.Parse(targetURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		http.Error(w, "invalid url", http.StatusBadRequest)
		return
	}
	doProxy(cfg, targetURL, w, r)
}

// handleDownload proxies file downloads via a clean /dl/<path> URL.
// The path is relative to the OPDS root (base path stripped by the client).
func handleDownload(w http.ResponseWriter, r *http.Request) {
	cfg := getConfig(r)
	if cfg == nil {
		http.Error(w, "not configured", http.StatusUnauthorized)
		return
	}
	base, err := url.Parse(cfg.URL)
	if err != nil {
		http.Error(w, "invalid config", http.StatusInternalServerError)
		return
	}
	basePath := strings.TrimRight(base.Path, "/")
	relPath := r.URL.EscapedPath()[len("/dl"):]
	if relPath == "" {
		relPath = "/"
	}
	targetURL := base.Scheme + "://" + base.Host + basePath + relPath
	if r.URL.RawQuery != "" {
		targetURL += "?" + r.URL.RawQuery
	}
	// Use downloadClient: longer timeout to handle on-the-fly EPUB/FB2 conversion.
	doProxyWith(downloadClient, cfg, targetURL, w, r)
}

func doProxy(cfg *Config, targetURL string, w http.ResponseWriter, r *http.Request) {
	doProxyWith(httpClient, cfg, targetURL, w, r)
}

func doProxyWith(client *http.Client, cfg *Config, targetURL string, w http.ResponseWriter, r *http.Request) {
	req, err := http.NewRequest("GET", targetURL, nil)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	req.Header.Set("User-Agent", "OPDS-Web-Client/1.0")
	if cfg.Username != "" {
		req.SetBasicAuth(cfg.Username, cfg.Password)
	}
	if rng := r.Header.Get("Range"); rng != "" {
		req.Header.Set("Range", rng)
	}

	resp, err := client.Do(req)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	for _, h := range []string{
		"Content-Type", "Content-Length", "Content-Disposition",
		"Content-Range", "Accept-Ranges", "Last-Modified", "ETag",
	} {
		if v := resp.Header.Get(h); v != "" {
			w.Header().Set(h, v)
		}
	}
	if ct := resp.Header.Get("Content-Type"); strings.HasPrefix(ct, "image/") {
		w.Header().Set("Cache-Control", "public, max-age=86400")
	}
	w.WriteHeader(resp.StatusCode)
	io.Copy(w, resp.Body)
}

// ── Helpers ───────────────────────────────────────────────────────────────────

func resolveURL(base, ref string) string {
	if ref == "" {
		return ""
	}
	if strings.HasPrefix(ref, "http://") || strings.HasPrefix(ref, "https://") {
		return ref
	}
	b, err := url.Parse(base)
	if err != nil {
		return ref
	}
	r, err := url.Parse(ref)
	if err != nil {
		return ref
	}
	return b.ResolveReference(r).String()
}

func mimeToFormat(mime string) string {
	mime = strings.ToLower(mime)
	// Strip parameters like ;type=... or ;profile=...
	if i := strings.Index(mime, ";"); i != -1 {
		mime = strings.TrimSpace(mime[:i])
	}
	switch mime {
	case "application/epub+zip":
		return "EPUB"
	case "application/fb2+zip", "application/x-fictionbook+xml", "application/fb2", "text/fb2+xml":
		return "FB2"
	case "application/x-mobipocket-ebook":
		return "MOBI"
	case "application/vnd.amazon.mobi8-ebook", "application/x-mobi8-ebook":
		return "AZW3"
	case "application/pdf":
		return "PDF"
	case "application/djvu", "image/vnd.djvu":
		return "DJVU"
	case "application/zip":
		return "ZIP"
	case "application/x-cbz", "application/vnd.comicbook+zip":
		return "CBZ"
	case "application/x-cbr":
		return "CBR"
	case "text/plain":
		return "TXT"
	default:
		parts := strings.Split(mime, "/")
		if len(parts) == 2 {
			ext := strings.TrimPrefix(parts[1], "x-")
			ext = strings.TrimPrefix(ext, "vnd.")
			return strings.ToUpper(ext)
		}
		return "FILE"
	}
}

// seriesFromCategories looks for this server's series tagging convention:
// <category term="series" label="Series Name #3">. The label is split into
// the series name and its trailing "#N" index, when present.
func seriesFromCategories(cats []Category) (name, index string) {
	for _, c := range cats {
		if !strings.EqualFold(c.Term, "series") {
			continue
		}
		label := strings.TrimSpace(c.Label)
		if i := strings.LastIndex(label, " #"); i != -1 {
			if idx := label[i+2:]; idx != "" && isDigits(idx) {
				return strings.TrimSpace(label[:i]), idx
			}
		}
		return label, ""
	}
	return "", ""
}

func isDigits(s string) bool {
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return s != ""
}

// seriesURL builds a link to this server's series listing, mirroring the
// "self" link format OPDS returns when browsing a series directly:
// {opds-root}/series/books?name=<series name>. This is specific to this
// server's convention (there's no standard OPDS series link), inferred
// from a sample feed.
func seriesURL(rootURL, name string) string {
	root, err := url.Parse(rootURL)
	if err != nil {
		return ""
	}
	u := *root
	u.Path = strings.TrimRight(root.Path, "/") + "/series/books"
	q := url.Values{}
	q.Set("name", name)
	u.RawQuery = q.Encode()
	return u.String()
}

// dcLanguage finds the first unmapped element named "language" (matched by
// local name only, so it works whether the server uses dc: or dcterms:)
// and returns its text content.
func dcLanguage(e Entry) string {
	for _, el := range e.Extra {
		if strings.EqualFold(el.XMLName.Local, "language") {
			return strings.TrimSpace(el.Value)
		}
	}
	return ""
}

// languageNames folds the spellings found in real catalogs to one code. Keep
// in step with langAliases in opds-ng (shared/store/lang.go): a book that
// server returns for a language must not then be hidden by our own filter.
var languageNames = map[string]string{
	"rus": "ru", "russian": "ru", "русский": "ru", "рус": "ru",
	"eng": "en", "english": "en", "английский": "en",
	"fre": "fr", "fra": "fr", "french": "fr", "французский": "fr",
	"spa": "es", "spanish": "es", "испанский": "es",
	"ger": "de", "deu": "de", "german": "de", "немецкий": "de",
	"und": "", "unknown": "",
}

var languagePrefix = regexp.MustCompile(`^\s*([a-zа-яё]{1,16})`)

// normalizeLanguage maps a raw dc:language value (an ISO 639-1/639-2 code, a
// BCP-47 tag like "ru-RU", or a bare name) to a 2-letter code when it's one
// of languageNames. Any other language keeps its leading word, so it isn't
// mistaken for a book with no language at all, which is what "" means.
func normalizeLanguage(raw string) string {
	m := languagePrefix.FindStringSubmatch(strings.ToLower(raw))
	if m == nil {
		return ""
	}
	if code, ok := languageNames[m[1]]; ok {
		return code
	}
	return m[1]
}

func stripHTML(s string) string {
	var b strings.Builder
	inTag := false
	for _, r := range s {
		switch {
		case r == '<':
			inTag = true
		case r == '>':
			inTag = false
			b.WriteRune(' ')
		case !inTag:
			b.WriteRune(r)
		}
	}
	// Collapse multiple spaces
	result := strings.Join(strings.Fields(b.String()), " ")
	return result
}
