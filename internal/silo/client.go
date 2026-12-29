// Package silo is a small client for the parts of Silo's /api/v2 HTTP API the
// plugin needs: finding episodes without a still, resolving their file path,
// and uploading a new still.
package silo

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// DefaultOrigin is used when no api_origin is configured.
const DefaultOrigin = "http://localhost:8080"

const (
	pageLimit    = 200
	maxPages     = 1000
	maxBodyBytes = 32 << 20
	crawlWorkers = 3
	maxRetries   = 4
)

// flexInt decodes a JSON number that Silo may send as an int, a float, a
// numeric string or null (null and unparsable values become 0).
type flexInt int

func (f *flexInt) UnmarshalJSON(b []byte) error {
	t := strings.Trim(strings.TrimSpace(string(b)), `"`)
	if t == "" || t == "null" {
		*f = 0
		return nil
	}
	if n, err := strconv.ParseInt(t, 10, 64); err == nil {
		*f = flexInt(n)
		return nil
	}
	if x, err := strconv.ParseFloat(t, 64); err == nil {
		*f = flexInt(x)
		return nil
	}
	*f = 0
	return nil
}

// flexBool decodes a bool that may be null, a string or a number.
type flexBool bool

func (f *flexBool) UnmarshalJSON(b []byte) error {
	switch strings.ToLower(strings.Trim(strings.TrimSpace(string(b)), `"`)) {
	case "true", "1":
		*f = true
	default:
		*f = false
	}
	return nil
}

// Client talks to Silo's /api/v2 API with an API key (Authorization: Bearer).
type Client struct {
	Origin string
	APIKey string
	HTTP   *http.Client

	mu              sync.Mutex
	profile         string
	profileResolved bool
	files           map[string]*seriesFiles
}

// seriesFiles is the cached file list of one series.
type seriesFiles struct {
	byID map[string]string // file_id -> file_path
	list []seriesFile
}

type seriesFile struct {
	path          string
	season, first int
	last          int
}

// New returns a client for origin using key.
func New(origin, key string) *Client {
	return &Client{Origin: origin, APIKey: key, HTTP: &http.Client{Timeout: 30 * time.Second}}
}

// APIError is a non-2xx answer from Silo.
type APIError struct {
	Status int
	Detail string
	Method string
	Path   string
}

func (e *APIError) Error() string {
	switch e.Status {
	case http.StatusUnauthorized:
		return "Silo rejected the API key (401 unauthorized); check the key in the plugin's Silo API settings"
	case http.StatusForbidden:
		return "Silo refused the request (403 forbidden); the API key needs admin access" + suffix(e.Detail)
	}
	return fmt.Sprintf("Silo %s %s failed: HTTP %d%s", e.Method, e.Path, e.Status, suffix(e.Detail))
}

func suffix(d string) string {
	if d == "" {
		return ""
	}
	return ": " + d
}

// Library is a Silo library.
type Library struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Type    string `json:"type"`
	Enabled bool   `json:"enabled"`
}

// Series is a TV series in a library.
type Series struct {
	ContentID string   `json:"content_id"`
	Title     string   `json:"title"`
	Genres    []string `json:"-"`
}

// UnmarshalJSON reads genres leniently: Silo sends a list of strings, but a
// list of {"name": ...} objects, a single string or null are accepted too.
func (s *Series) UnmarshalJSON(b []byte) error {
	var raw struct {
		ContentID string          `json:"content_id"`
		Title     string          `json:"title"`
		Genres    json.RawMessage `json:"genres"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	s.ContentID, s.Title, s.Genres = raw.ContentID, raw.Title, parseGenres(raw.Genres)
	return nil
}

func parseGenres(raw json.RawMessage) []string {
	if len(raw) == 0 {
		return nil
	}
	var strs []string
	if json.Unmarshal(raw, &strs) == nil {
		return strs
	}
	var one string
	if json.Unmarshal(raw, &one) == nil && one != "" {
		return []string{one}
	}
	var objs []struct {
		Name string `json:"name"`
	}
	if json.Unmarshal(raw, &objs) == nil {
		var out []string
		for _, o := range objs {
			if o.Name != "" {
				out = append(out, o.Name)
			}
		}
		return out
	}
	return nil
}

// IsAnimatedSeries reports whether genres mark a series as a cartoon.
func IsAnimatedSeries(genres []string) bool {
	for _, g := range genres {
		switch strings.ToLower(strings.TrimSpace(g)) {
		case "animation", "animated", "anime", "cartoon":
			return true
		}
	}
	return false
}

// Season is one season of a series.
type Season struct {
	ContentID     string `json:"content_id"`
	SeasonNumber  int    `json:"season_number"`
	Title         string `json:"title"`
	EpisodeCount  int    `json:"episode_count"`
	IsSpecials    bool   `json:"is_specials"`
	AirDate       string `json:"air_date,omitempty"`
	PlayContentID string `json:"play_content_id,omitempty"`
}

// Episode is one episode with its still state.
type Episode struct {
	ContentID   string `json:"content_id"`
	SeriesID    string `json:"series_id"`
	SeriesTitle string `json:"series_title"`
	// SeriesGenres are the genres of the parent series.
	SeriesGenres    []string `json:"-"`
	SeasonNumber    int      `json:"season_number"`
	EpisodeNumber   int      `json:"episode_number"`
	Title           string   `json:"title"`
	StillURL        string   `json:"still_url"`
	HasEpisodeStill bool     `json:"has_still"`
	LibraryID       string   `json:"library_id,omitempty"`
	// EpisodeNumberEnd is the last episode of a multi-episode file (S01E05-E06).
	EpisodeNumberEnd int
	// Files are the local files Silo has for the episode; empty means unripped.
	Files []EpisodeFile
	// FileID is Files[0].FileID.
	FileID string
}

// EpisodeFile is one file entry on an episode.
type EpisodeFile struct {
	FileID string
}

// Label renders "S01E02", or "S01E05-E06" for a multi-episode file.
func (e Episode) Label() string {
	if e.EpisodeNumberEnd > e.EpisodeNumber {
		return fmt.Sprintf("S%02dE%02d-E%02d", e.SeasonNumber, e.EpisodeNumber, e.EpisodeNumberEnd)
	}
	return fmt.Sprintf("S%02dE%02d", e.SeasonNumber, e.EpisodeNumber)
}

// Applied is Silo's answer to an image upload (AdminImageApplied).
type Applied struct {
	ContentID  string `json:"content_id"`
	ImageURL   string `json:"image_url"`
	Revision   string `json:"revision"`
	StoredPath string `json:"stored_path"`
	Thumbhash  string `json:"thumbhash"`
}

type pageInfo struct {
	HasMore    bool   `json:"has_more"`
	NextCursor string `json:"next_cursor"`
}

func (c *Client) base() (string, error) {
	o := strings.TrimRight(strings.TrimSpace(c.Origin), "/")
	if o == "" {
		o = DefaultOrigin
	}
	u, err := url.Parse(o)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("invalid api_origin %q: want http(s)://host:port", c.Origin)
	}
	return o, nil
}

// do sends a request and returns the body of a 2xx answer. Requests are
// retried up to maxRetries times on 429/502/503/504 (POST: 429/503 only), honoring Retry-After (up
// to 8s) or backing off 250ms, 750ms, 1.5s, 3s. The body is a byte slice so
// every attempt sends a fresh reader.
func (c *Client) do(ctx context.Context, method, path string, query url.Values, body []byte, contentType string, profile bool) ([]byte, error) {
	for attempt := 0; ; attempt++ {
		data, retryAfter, err := c.doOnce(ctx, method, path, query, body, contentType, profile)
		var ae *APIError
		if err == nil || attempt >= maxRetries || !errors.As(err, &ae) || !retryable(method, ae.Status) {
			return data, err
		}
		wait := []time.Duration{250 * time.Millisecond, 750 * time.Millisecond, 1500 * time.Millisecond, 3000 * time.Millisecond}[attempt]
		if retryAfter > 0 && retryAfter <= 8*time.Second {
			wait = retryAfter
		}
		if dl, ok := ctx.Deadline(); ok && time.Until(dl) < wait+2*time.Second {
			return data, err // too little time left to wait and try again
		}
		slog.Warn("silo request will be retried", "path", path, "status", ae.Status, "attempt", attempt+1, "wait", wait)
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// retryable reports whether a failed request may be repeated. Only idempotent
// GETs are retried on gateway errors; an upload (POST) is retried only on 429
// and 503, where Silo is known not to have processed it.
func retryable(method string, status int) bool {
	if method == http.MethodGet {
		return status == 429 || status == 502 || status == 503 || status == 504
	}
	return status == 429 || status == 503
}

func parseRetryAfter(v string) time.Duration {
	if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n > 0 {
		return time.Duration(n) * time.Second
	}
	return 0
}

func (c *Client) doOnce(ctx context.Context, method, path string, query url.Values, body []byte, contentType string, profile bool) ([]byte, time.Duration, error) {
	if strings.TrimSpace(c.APIKey) == "" {
		return nil, 0, errors.New("no Silo API key configured")
	}
	base, err := c.base()
	if err != nil {
		return nil, 0, err
	}
	full := base + path
	if len(query) > 0 {
		full += "?" + query.Encode()
	}
	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, full, rdr)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(c.APIKey))
	req.Header.Set("Accept", "application/json")
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if profile {
		id, err := c.profileID(ctx)
		if err != nil {
			return nil, 0, err
		}
		if id != "" {
			req.Header.Set("X-Profile-Id", id)
		}
	}
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("cannot reach Silo at %s: %w", base, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
	if err != nil {
		return nil, 0, err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, parseRetryAfter(resp.Header.Get("Retry-After")), &APIError{Status: resp.StatusCode, Method: method, Path: path, Detail: problemDetail(data)}
	}
	return data, 0, nil
}

func problemDetail(data []byte) string {
	var p struct {
		Detail  string `json:"detail"`
		Title   string `json:"title"`
		Message string `json:"message"`
		Error   string `json:"error"`
	}
	if json.Unmarshal(data, &p) != nil {
		return ""
	}
	for _, s := range []string{p.Detail, p.Message, p.Error, p.Title} {
		if s != "" {
			return s
		}
	}
	return ""
}

func (c *Client) getJSON(ctx context.Context, path string, query url.Values, profile bool, out any) error {
	data, err := c.do(ctx, http.MethodGet, path, query, nil, "", profile)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("unexpected response from Silo %s: %w", path, err)
	}
	return nil
}

// profileID resolves (and caches) the profile sent as X-Profile-Id: the
// account's primary profile from GET /api/v2/profiles.
func (c *Client) profileID(ctx context.Context) (string, error) {
	c.mu.Lock()
	id, resolved := c.profile, c.profileResolved
	c.mu.Unlock()
	if resolved {
		return id, nil
	}
	var out struct {
		Items []struct {
			ID        string `json:"id"`
			IsPrimary bool   `json:"is_primary"`
		} `json:"items"`
	}
	if err := c.getJSON(ctx, "/api/v2/profiles", nil, false, &out); err != nil {
		return "", err
	}
	for _, p := range out.Items {
		if p.IsPrimary {
			id = p.ID
			break
		}
	}
	if id == "" && len(out.Items) > 0 {
		id = out.Items[0].ID
	}
	c.mu.Lock()
	c.profile, c.profileResolved = id, true
	c.mu.Unlock()
	return id, nil
}

// ListTVLibraries returns enabled TV libraries (type "series" or "mixed").
// filter holds library names or IDs (case-insensitive); empty means all.
func (c *Client) ListTVLibraries(ctx context.Context, filter []string) ([]Library, error) {
	var out struct {
		Items []Library `json:"items"`
	}
	if err := c.getJSON(ctx, "/api/v2/libraries", nil, false, &out); err != nil {
		return nil, err
	}
	var libs []Library
	for _, l := range out.Items {
		t := strings.ToLower(l.Type)
		if !l.Enabled || (t != "series" && t != "mixed") {
			continue
		}
		if len(filter) > 0 && !matchesFilter(l, filter) {
			continue
		}
		libs = append(libs, l)
	}
	return libs, nil
}

func matchesFilter(l Library, filter []string) bool {
	for _, f := range filter {
		f = strings.TrimSpace(f)
		if f != "" && (f == l.ID || strings.EqualFold(f, l.Name)) {
			return true
		}
	}
	return false
}

// ListSeries pages through every series of a library.
func (c *Client) ListSeries(ctx context.Context, libraryID string) ([]Series, error) {
	var all []Series
	cursor := ""
	for range maxPages {
		q := url.Values{"library_id": {libraryID}, "type": {"series"}, "limit": {strconv.Itoa(pageLimit)}, "skip_total": {"true"}}
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		var out struct {
			Items []Series  `json:"items"`
			Page  *pageInfo `json:"page"`
		}
		if err := c.getJSON(ctx, "/api/v2/catalog", q, true, &out); err != nil {
			return nil, err
		}
		all = append(all, out.Items...)
		if out.Page == nil || !out.Page.HasMore || out.Page.NextCursor == "" || out.Page.NextCursor == cursor {
			return all, nil
		}
		cursor = out.Page.NextCursor
	}
	return all, nil
}

// ListSeasons lists the seasons of a series. The endpoint takes no query
// parameters (Silo rejects unknown ones with HTTP 422), so it is one plain GET.
func (c *Client) ListSeasons(ctx context.Context, seriesID string) ([]Season, error) {
	var out struct {
		Items []struct {
			ContentID    string   `json:"content_id"`
			SeasonNumber flexInt  `json:"season_number"`
			Title        string   `json:"title"`
			EpisodeCount flexInt  `json:"episode_count"`
			IsSpecials   flexBool `json:"is_specials"`
		} `json:"items"`
	}
	if err := c.getJSON(ctx, "/api/v2/catalog/series/"+url.PathEscape(seriesID)+"/seasons", nil, true, &out); err != nil {
		return nil, err
	}
	seasons := make([]Season, 0, len(out.Items))
	for _, it := range out.Items {
		seasons = append(seasons, Season{ContentID: it.ContentID, SeasonNumber: int(it.SeasonNumber), Title: it.Title,
			EpisodeCount: int(it.EpisodeCount), IsSpecials: bool(it.IsSpecials)})
	}
	return seasons, nil
}

// ListEpisodes lists the episodes of one season. HasEpisodeStill is true only
// when Silo has a still_url that is a real episode still: still_is_episode_still
// is false when series artwork stands in, and absent when provenance is unknown
// (an absent flag with a URL counts as a still).
func (c *Client) ListEpisodes(ctx context.Context, seriesID string, seasonNum int) ([]Episode, error) {
	var out struct {
		Items []struct {
			ContentID     string  `json:"content_id"`
			SeasonNumber  flexInt `json:"season_number"`
			EpisodeNumber flexInt `json:"episode_number"`
			EpisodeEnd    flexInt `json:"episode_number_end"`
			Files         []struct {
				FileID string `json:"file_id"`
				ID     string `json:"id"`
			} `json:"files"`
			Title     string    `json:"title"`
			StillURL  string    `json:"still_url"`
			IsEpStill *flexBool `json:"still_is_episode_still"`
		} `json:"items"`
	}
	path := "/api/v2/catalog/series/" + url.PathEscape(seriesID) + "/seasons/" + strconv.Itoa(seasonNum) + "/episodes"
	if err := c.getJSON(ctx, path, nil, true, &out); err != nil {
		return nil, err
	}
	eps := make([]Episode, 0, len(out.Items))
	for _, it := range out.Items {
		var files []EpisodeFile
		for _, f := range it.Files {
			id := f.FileID
			if id == "" {
				id = f.ID
			}
			files = append(files, EpisodeFile{FileID: id})
		}
		fid := ""
		if len(files) > 0 {
			fid = files[0].FileID
		}
		eps = append(eps, Episode{EpisodeNumberEnd: int(it.EpisodeEnd), Files: files, FileID: fid,
			ContentID: it.ContentID, SeriesID: seriesID, SeasonNumber: int(it.SeasonNumber), EpisodeNumber: int(it.EpisodeNumber),
			Title: it.Title, StillURL: it.StillURL,
			HasEpisodeStill: it.StillURL != "" && (it.IsEpStill == nil || bool(*it.IsEpStill)),
		})
	}
	return eps, nil
}

// Crawl is the result of ListAllEpisodes.
type Crawl struct {
	Libraries int
	Series    int
	Episodes  []Episode
}

// ListAllEpisodes walks libraries -> series -> seasons -> episodes. progress
// (optional) is told how many series are done out of the total. A series that
// fails is skipped and reported in the returned error list; ctx errors abort.
func (c *Client) ListAllEpisodes(ctx context.Context, filter []string, progress func(done, total int)) (Crawl, []error, error) {
	libs, err := c.ListTVLibraries(ctx, filter)
	if err != nil {
		return Crawl{}, nil, err
	}
	type job struct {
		lib Library
		s   Series
	}
	var jobs []job
	for _, l := range libs {
		series, err := c.ListSeries(ctx, l.ID)
		if err != nil {
			return Crawl{}, nil, fmt.Errorf("library %q: %w", l.Name, err)
		}
		for _, s := range series {
			jobs = append(jobs, job{l, s})
		}
	}
	c.mu.Lock()
	c.files = nil
	c.mu.Unlock()
	parent := ctx
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	res := Crawl{Libraries: len(libs), Series: len(jobs)}
	results := make([][]Episode, len(jobs))
	var errs []error
	var mu sync.Mutex
	done := 0
	var wg sync.WaitGroup
	idx := make(chan int)
	var fatal error
	for range crawlWorkers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range idx {
				eps, err := c.seriesEpisodes(ctx, jobs[i].s, jobs[i].lib.ID)
				mu.Lock()
				if err != nil {
					var ae *APIError
					if errors.As(err, &ae) && (ae.Status == 401 || ae.Status == 403) {
						if fatal == nil {
							fatal = err
						}
						cancel() // bad credentials: stop the whole crawl now
					} else if ctx.Err() != nil {
						if fatal == nil {
							fatal = ctx.Err()
						}
					} else {
						slog.Warn("could not read series", "series_id", jobs[i].s.ContentID, "series_title", jobs[i].s.Title, "err", err)
						errs = append(errs, fmt.Errorf("%s: %w", jobs[i].s.Title, err))
					}
				}
				results[i] = eps
				done++
				d := done
				mu.Unlock()
				if progress != nil {
					progress(d, len(jobs))
				}
			}
		}()
	}
loop:
	for i := range jobs {
		select {
		case idx <- i:
		case <-ctx.Done():
			break loop
		}
	}
	close(idx)
	wg.Wait()
	if fatal != nil {
		return res, errs, fatal
	}
	if err := parent.Err(); err != nil {
		return res, errs, err
	}
	for _, eps := range results {
		res.Episodes = append(res.Episodes, eps...)
	}
	return res, errs, nil
}

func (c *Client) seriesEpisodes(ctx context.Context, s Series, libraryID string) ([]Episode, error) {
	seasons, err := c.ListSeasons(ctx, s.ContentID)
	if err != nil {
		return nil, err
	}
	var out []Episode
	for _, se := range seasons {
		eps, err := c.ListEpisodes(ctx, s.ContentID, se.SeasonNumber)
		if err != nil {
			return out, err
		}
		for i := range eps {
			eps[i].SeriesTitle = s.Title
			eps[i].SeriesGenres = s.Genres
			eps[i].LibraryID = libraryID
		}
		out = append(out, eps...)
	}
	return out, nil
}

// GetItemFilePath returns the first file_path Silo knows for an item
// (GET /api/v2/admin/items/{id}/files).
func (c *Client) GetItemFilePath(ctx context.Context, contentID string) (string, error) {
	var out struct {
		Items []struct {
			FilePath string `json:"file_path"`
		} `json:"items"`
	}
	q := url.Values{"limit": {"20"}}
	if err := c.getJSON(ctx, "/api/v2/admin/items/"+url.PathEscape(contentID)+"/files", q, true, &out); err != nil {
		return "", err
	}
	for _, f := range out.Items {
		if p := strings.TrimSpace(f.FilePath); p != "" {
			return p, nil
		}
	}
	return "", fmt.Errorf("Silo has no file path for item %s", contentID)
}

// UploadStill stores jpeg as the item's still
// (POST /api/v2/admin/items/{id}/images/upload, multipart type=still).
func (c *Client) UploadStill(ctx context.Context, contentID string, jpeg []byte) (Applied, error) {
	if len(jpeg) == 0 {
		return Applied{}, errors.New("empty image")
	}
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	if err := w.WriteField("type", "still"); err != nil {
		return Applied{}, err
	}
	h := textproto.MIMEHeader{}
	h.Set("Content-Disposition", `form-data; name="image"; filename="still.jpg"`)
	h.Set("Content-Type", "image/jpeg")
	part, err := w.CreatePart(h)
	if err != nil {
		return Applied{}, err
	}
	if _, err := part.Write(jpeg); err != nil {
		return Applied{}, err
	}
	if err := w.Close(); err != nil {
		return Applied{}, err
	}
	data, err := c.do(ctx, http.MethodPost, "/api/v2/admin/items/"+url.PathEscape(contentID)+"/images/upload", nil, buf.Bytes(), w.FormDataContentType(), true)
	if err != nil {
		return Applied{}, err
	}
	var a Applied
	if err := json.Unmarshal(data, &a); err != nil {
		return Applied{}, fmt.Errorf("unexpected upload response: %w", err)
	}
	return a, nil
}

// loadSeriesFiles returns (and caches) every file Silo has for a series
// (GET /api/v2/admin/items/{series_id}/files, paged by cursor).
func (c *Client) loadSeriesFiles(ctx context.Context, seriesID string) (*seriesFiles, error) {
	c.mu.Lock()
	sf := c.files[seriesID]
	c.mu.Unlock()
	if sf != nil {
		return sf, nil
	}
	sf = &seriesFiles{byID: map[string]string{}}
	cursor := ""
	for range maxPages {
		q := url.Values{"limit": {"200"}}
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		var out struct {
			Items []struct {
				ID            string  `json:"id"`
				FileID        string  `json:"file_id"`
				FilePath      string  `json:"file_path"`
				SeasonNumber  flexInt `json:"season_number"`
				EpisodeNumber flexInt `json:"episode_number"`
				EpisodeEnd    flexInt `json:"episode_number_end"`
			} `json:"items"`
			Page *pageInfo `json:"page"`
		}
		if err := c.getJSON(ctx, "/api/v2/admin/items/"+url.PathEscape(seriesID)+"/files", q, true, &out); err != nil {
			return nil, err
		}
		for _, it := range out.Items {
			p := strings.TrimSpace(it.FilePath)
			if p == "" {
				continue
			}
			for _, id := range []string{it.ID, it.FileID} {
				if id != "" {
					sf.byID[id] = p
				}
			}
			if it.EpisodeNumber > 0 {
				sf.list = append(sf.list, seriesFile{path: p, season: int(it.SeasonNumber), first: int(it.EpisodeNumber), last: int(it.EpisodeEnd)})
			}
		}
		if out.Page == nil || !out.Page.HasMore || out.Page.NextCursor == "" || out.Page.NextCursor == cursor {
			break
		}
		cursor = out.Page.NextCursor
	}
	c.mu.Lock()
	if c.files == nil {
		c.files = map[string]*seriesFiles{}
	}
	c.files[seriesID] = sf
	c.mu.Unlock()
	return sf, nil
}

// ResolveFilePath finds the local file of an episode, safest match first:
// the episode's file_id in its parent series' file list, then the episode's
// own files, and only then season and episode number (or range). The number
// match is skipped when the season is 0/unknown so a missing season number
// can never pick another episode's file.
func (c *Client) ResolveFilePath(ctx context.Context, ep Episode) (string, error) {
	p, fromCache, err := c.resolveFilePath(ctx, ep)
	if err != nil || !fromCache {
		return p, err
	}
	if _, serr := os.Stat(p); serr == nil {
		return p, nil
	}
	// The cached path may be stale (renamed file): refetch the series once.
	c.mu.Lock()
	delete(c.files, ep.SeriesID)
	c.mu.Unlock()
	p2, _, err2 := c.resolveFilePath(ctx, ep)
	if err2 != nil {
		return p, nil
	}
	return p2, nil
}

// resolveFilePath does the lookup; fromCache is true when the path came from
// the series file list.
func (c *Client) resolveFilePath(ctx context.Context, ep Episode) (string, bool, error) {
	var sf *seriesFiles
	if ep.SeriesID != "" {
		var err error
		sf, err = c.loadSeriesFiles(ctx, ep.SeriesID)
		if err != nil && ctx.Err() != nil {
			return "", false, ctx.Err()
		}
		if err != nil {
			slog.Warn("could not list series files; falling back to the episode's own files", "series_id", ep.SeriesID, "err", err)
			sf = nil
		}
	}
	if sf != nil {
		for _, f := range ep.Files {
			if f.FileID == "" {
				continue
			}
			if p := sf.byID[f.FileID]; p != "" {
				return p, true, nil
			}
		}
	}
	p, err := c.GetItemFilePath(ctx, ep.ContentID)
	if err == nil {
		return p, false, nil
	}
	if ctx.Err() != nil {
		return "", false, ctx.Err()
	}
	if sf != nil && ep.SeasonNumber != 0 {
		for _, f := range sf.list {
			last := f.last
			if last < f.first {
				last = f.first
			}
			if f.season != 0 && f.season == ep.SeasonNumber && ep.EpisodeNumber >= f.first && ep.EpisodeNumber <= last {
				return f.path, true, nil
			}
		}
	}
	return "", false, err
}
