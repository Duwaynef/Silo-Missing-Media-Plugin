// Package webui serves the admin picker UI and its JSON API over Silo's
// http_routes.v1 capability.
package webui

import (
	"context"
	crand "crypto/rand"
	"crypto/subtle"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"math/rand/v2"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Duwaynef/Silo-Missing-Media-Plugin/internal/history"
	"github.com/Duwaynef/Silo-Missing-Media-Plugin/internal/silo"
	"github.com/Duwaynef/Silo-Missing-Media-Plugin/internal/thumb"
	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/httproute"
	"google.golang.org/protobuf/types/known/structpb"
)

//go:embed index.html
var indexHTML string

// Route paths served by the plugin.
const (
	PagePath     = "/missing-media"
	EpisodesPath = "/missing-media/api/episodes"
	SavePath     = "/missing-media/api/save"
	ProbePath    = "/missing-media/api/probe"
	FramePath    = "/missing-media/api/frame"
	RankPath     = "/missing-media/api/rank"
)

const (
	previewFrameTime = 30 * time.Second
	defaultCacheTTL  = 2 * time.Minute
	defaultListWait  = 7 * time.Second
	crawlTimeout     = 15 * time.Minute
	maxBody          = 64 << 10
	maxRankBody      = 16 << 20
	maxRankImages    = 25
	rankTimeout      = 7 * time.Second
	maxIDLen         = 200
)

// Handler implements the plugin's HTTP routes.
type Handler struct {
	// Config returns the current plugin configuration.
	Config func() thumb.Config
	// Tools resolves ffmpeg/ffprobe; defaults to thumb.ResolveTools.
	Tools func(thumb.Config) (thumb.Tools, error)
	// Rand returns a float in [0,1); defaults to math/rand/v2.
	Rand func() float64
	// CacheTTL is how long the episode list is cached (default 2 minutes;
	// negative disables caching).
	CacheTTL time.Duration
	// ListWait is how long GET episodes waits for a crawl before answering
	// "loading" (default 7s, shortened to stay 2s inside the request deadline).
	ListWait time.Duration
	// History records stills uploaded through the picker; when nil the default
	// file (history.DefaultPath) is opened on first use.
	History *history.Store
	// TaskStatus reports the background scheduled auto-fill run; optional.
	TaskStatus func() TaskStatusSnapshot

	histOnce sync.Once

	mu   sync.Mutex
	csrf map[int]string

	clientMu  sync.Mutex
	client    *silo.Client
	clientKey string

	cacheMu sync.Mutex
	cur     *episodeLoad // last good (or first, still running) crawl
	next    *episodeLoad // refresh crawl running while cur stays served

	pathMu sync.Mutex
	paths  map[string]string
}

// episodeLoad is one (possibly still running) crawl of Silo's episodes.
type episodeLoad struct {
	key   string
	ready chan struct{}
	at    time.Time

	done, total atomic.Int64
	eps         []silo.Episode
	byID        map[string]*silo.Episode
	warnings    int
	skippedErrs []string
	err         error
}

func (l *episodeLoad) finished() bool {
	select {
	case <-l.ready:
		return true
	default:
		return false
	}
}

func (h *Handler) cacheTTL() time.Duration {
	if h.CacheTTL == 0 {
		return defaultCacheTTL
	}
	return h.CacheTTL
}

func (h *Handler) siloClient(cfg thumb.Config) *silo.Client {
	k := cfg.SiloOrigin + "\n" + cfg.APIKey
	h.clientMu.Lock()
	defer h.clientMu.Unlock()
	if h.client == nil || h.clientKey != k {
		h.client, h.clientKey = silo.New(cfg.SiloOrigin, cfg.APIKey), k
	}
	return h.client
}

func loadKey(cfg thumb.Config) string {
	return cfg.SiloOrigin + "\n" + cfg.APIKey + "\n" + strings.Join(cfg.LibraryFilter, "\n")
}

// promoteLocked swaps in a finished refresh crawl (cacheMu held). A failed
// refresh is dropped and the previous episodes stay; the failure still counts
// as a cache check so it is not retried on every request.
func (h *Handler) promoteLocked() {
	n := h.next
	if n == nil || !n.finished() {
		return
	}
	h.next = nil
	if n.err == nil {
		h.cur = n
	} else if h.cur != nil {
		slog.Warn("episode refresh failed; keeping the previous list", "error", n.err)
		h.cur.at = time.Now()
	}
}

func (h *Handler) startLoad(cfg thumb.Config, key string) *episodeLoad {
	l := &episodeLoad{key: key, ready: make(chan struct{})}
	client := h.siloClient(cfg)
	go func() {
		defer close(l.ready)
		ctx, cancel := context.WithTimeout(context.Background(), crawlTimeout)
		defer cancel()
		crawl, errs, err := client.ListAllEpisodes(ctx, cfg.LibraryFilter, func(d, t int) {
			l.done.Store(int64(d))
			l.total.Store(int64(t))
		})
		l.at = time.Now()
		if err != nil {
			l.err = err
			return
		}
		l.warnings = len(errs)
		for i, e := range errs {
			if i >= 8 {
				break
			}
			l.skippedErrs = append(l.skippedErrs, e.Error())
		}
		l.eps = crawl.Episodes
		sort.SliceStable(l.eps, func(a, b int) bool {
			x, y := l.eps[a], l.eps[b]
			if x.SeriesTitle != y.SeriesTitle {
				return strings.ToLower(x.SeriesTitle) < strings.ToLower(y.SeriesTitle)
			}
			if x.SeasonNumber != y.SeasonNumber {
				return x.SeasonNumber < y.SeasonNumber
			}
			return x.EpisodeNumber < y.EpisodeNumber
		})
		l.byID = make(map[string]*silo.Episode, len(l.eps))
		for i := range l.eps {
			l.byID[l.eps[i].ContentID] = &l.eps[i]
		}
	}()
	return l
}

// ensureLoad returns the crawl to serve for cfg, plus a refresh crawl that is
// still running (nil when none). A stale or refreshed cache keeps serving the
// last finished crawl until the new one completes and is swapped in. A failed
// first crawl is handed out once and then forgotten so the next call retries.
func (h *Handler) ensureLoad(cfg thumb.Config, refresh bool) (cur, pending *episodeLoad) {
	key := loadKey(cfg)
	ttl := h.cacheTTL()
	h.cacheMu.Lock()
	defer h.cacheMu.Unlock()
	if h.cur != nil && h.cur.key != key {
		h.cur, h.next = nil, nil // settings changed: start over
	}
	h.promoteLocked()
	l := h.cur
	switch {
	case l == nil:
		h.cur = h.startLoad(cfg, key)
		return h.cur, nil
	case !l.finished():
		return l, nil // first crawl still running: share it
	case l.err != nil:
		h.cur = nil
		return l, nil
	}
	if h.next != nil {
		return l, h.next
	}
	if refresh || ttl <= 0 || time.Since(l.at) >= ttl {
		h.next = h.startLoad(cfg, key)
		return l, h.next
	}
	return l, nil
}

// markHasStill flips the cached episode after a successful upload so the list
// stays accurate without re-crawling Silo.
func (h *Handler) markHasStill(contentID string) {
	h.cacheMu.Lock()
	defer h.cacheMu.Unlock()
	h.promoteLocked()
	if l := h.cur; l != nil && l.finished() && l.err == nil {
		if ep := l.byID[contentID]; ep != nil {
			ep.HasEpisodeStill = true
		}
	}
}

func (h *Handler) episodeMeta(contentID string) (silo.Episode, bool) {
	h.cacheMu.Lock()
	defer h.cacheMu.Unlock()
	h.promoteLocked()
	if l := h.cur; l != nil && l.finished() && l.err == nil {
		if ep := l.byID[contentID]; ep != nil {
			return *ep, true
		}
	}
	return silo.Episode{}, false
}

type apiError struct {
	Error string `json:"error"`
}

// Handle dispatches a request. Every route is admin-only.
func (h *Handler) Handle(ctx context.Context, req *pluginv1.HandleHTTPRequest) *pluginv1.HandleHTTPResponse {
	if req == nil {
		return jsonResp(http.StatusForbidden, apiError{"admin access required"})
	}
	viewer, ok := httproute.ViewerOf(req)
	if !ok || !viewer.Admin {
		return jsonResp(http.StatusForbidden, apiError{"admin access required"})
	}
	path := strings.TrimRight(req.GetPath(), "/")
	method := req.GetMethod()
	if method == http.MethodPost && !h.validCSRF(viewer.UserID, req.GetBody()) {
		return jsonResp(http.StatusForbidden, apiError{"request token is invalid; reload the page"})
	}
	switch {
	case method == http.MethodGet && path == PagePath:
		return h.page(viewer)
	case method == http.MethodGet && path == EpisodesPath:
		return h.episodes(ctx, req)
	case method == http.MethodPost && path == ProbePath:
		return h.probe(ctx, req.GetBody())
	case method == http.MethodPost && path == FramePath:
		return h.frame(ctx, req.GetBody())
	case method == http.MethodPost && path == RankPath:
		return h.rank(ctx, req.GetBody())
	case method == http.MethodPost && path == SavePath:
		return h.save(ctx, req.GetBody())
	}
	return jsonResp(http.StatusNotFound, apiError{"not found"})
}

func (h *Handler) config() thumb.Config {
	if h.Config == nil {
		return thumb.DefaultConfig()
	}
	return h.Config()
}

func (h *Handler) tools(cfg thumb.Config) (thumb.Tools, error) {
	if h.Tools != nil {
		return h.Tools(cfg)
	}
	return thumb.ResolveTools(cfg.FFmpegPath, cfg.FFprobePath)
}

// CSRFToken returns (creating if needed) the per-admin request token.
func (h *Handler) CSRFToken(userID int) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.csrf == nil {
		h.csrf = map[int]string{}
	}
	if t := h.csrf[userID]; t != "" {
		return t
	}
	b := make([]byte, 24)
	if _, err := crand.Read(b); err != nil {
		return ""
	}
	t := hex.EncodeToString(b)
	h.csrf[userID] = t
	return t
}

func (h *Handler) validCSRF(userID int, body []byte) bool {
	var p struct {
		CSRFToken string `json:"csrf_token"`
	}
	if json.Unmarshal(body, &p) != nil || p.CSRFToken == "" {
		return false
	}
	h.mu.Lock()
	want := h.csrf[userID]
	h.mu.Unlock()
	return want != "" && subtle.ConstantTimeCompare([]byte(want), []byte(p.CSRFToken)) == 1
}

func safeTheme(theme string) string {
	switch t := strings.ToLower(strings.TrimSpace(theme)); t {
	case "midnight-cinema", "cinema-light", "cobalt-studio", "oxblood-noir", "evergreen-studio":
		return t
	}
	return "midnight-cinema"
}

func (h *Handler) page(v httproute.Viewer) *pluginv1.HandleHTTPResponse {
	body := strings.NewReplacer("{{CSRF}}", h.CSRFToken(v.UserID), "{{THEME}}", safeTheme(v.Theme)).Replace(indexHTML)
	return &pluginv1.HandleHTTPResponse{StatusCode: http.StatusOK, Body: []byte(body), Headers: map[string]string{
		"Content-Type": "text/html; charset=utf-8", "Cache-Control": "no-store",
		"Referrer-Policy": "no-referrer",
	}}
}

func queryValue(req *pluginv1.HandleHTTPRequest, key string) string {
	v := req.GetQuery().GetFields()[key]
	if v == nil {
		return ""
	}
	if l := v.GetListValue(); l != nil && len(l.GetValues()) > 0 {
		v = l.GetValues()[0]
	}
	switch v.GetKind().(type) {
	case *structpb.Value_BoolValue:
		return strconv.FormatBool(v.GetBoolValue())
	case *structpb.Value_NumberValue:
		return strconv.FormatFloat(v.GetNumberValue(), 'f', -1, 64)
	}
	return v.GetStringValue()
}

type apiEpisode struct {
	ContentID        string      `json:"content_id"`
	SeriesTitle      string      `json:"series_title"`
	SeasonNumber     int         `json:"season_number"`
	EpisodeNumber    int         `json:"episode_number"`
	EpisodeNumberEnd int         `json:"episode_number_end,omitempty"`
	SeriesContentID  string      `json:"series_content_id"`
	FileID           string      `json:"file_id"`
	Label            string      `json:"label"`
	Title            string      `json:"title"`
	HasStill         bool        `json:"has_still"`
	StillURL         string      `json:"still_url"`
	ClipQuery        string      `json:"clip_query"`
	History          *apiHistory `json:"history,omitempty"`
}

type apiHistory struct {
	Timestamp float64 `json:"timestamp"`
	Source    string  `json:"source"`
	CLIPScore float64 `json:"clip_score,omitempty"`
	UpdatedAt string  `json:"updated_at"`
}

// TaskStatusSnapshot is the state of the background auto-fill run.
type TaskStatusSnapshot struct {
	Running         bool   `json:"running"`
	StartedAt       string `json:"started_at,omitempty"`
	FinishedAt      string `json:"finished_at,omitempty"`
	LastError       string `json:"last_error,omitempty"`
	Uploaded        int    `json:"uploaded"`
	Failed          int    `json:"failed"`
	EpisodesChecked int    `json:"episodes_checked"`
	Limited         bool   `json:"limited"`
}

// episodesJSON attaches the background-run status to an episodes response.
func (h *Handler) episodesJSON(r episodesResponse) *pluginv1.HandleHTTPResponse {
	if h.TaskStatus != nil {
		if st := h.TaskStatus(); st.Running || st.FinishedAt != "" {
			r.TaskStatus = &st
		}
	}
	return jsonResp(http.StatusOK, r)
}

type episodesResponse struct {
	TaskStatus    *TaskStatusSnapshot `json:"task_status,omitempty"`
	Episodes      []apiEpisode        `json:"episodes"`
	Total         int                 `json:"total"`
	Missing       int                 `json:"missing"`
	Configured    bool                `json:"configured"`
	Loading       bool                `json:"loading,omitempty"`
	Progress      string              `json:"progress,omitempty"`
	Warnings      int                 `json:"warnings,omitempty"`
	SkippedErrors []string            `json:"skipped_errors,omitempty"`
	Message       string              `json:"message,omitempty"`
	Refreshing    bool                `json:"refreshing,omitempty"`
}

func (h *Handler) historyStore() *history.Store {
	h.histOnce.Do(func() {
		if h.History == nil {
			var err error
			if h.History, err = history.Open(history.DefaultPath()); err != nil {
				slog.Warn("could not read update history", "error", err)
			}
		}
	})
	return h.History
}

func (h *Handler) episodes(ctx context.Context, req *pluginv1.HandleHTTPRequest) *pluginv1.HandleHTTPResponse {
	cfg := h.config()
	if strings.TrimSpace(cfg.APIKey) == "" {
		return h.episodesJSON(episodesResponse{Episodes: []apiEpisode{}, Configured: false,
			Message: "Set your Silo API key in Missing Media plugin settings to load episodes."})
	}
	refresh := queryValue(req, "refresh")
	l, pending := h.ensureLoad(cfg, refresh == "1" || strings.EqualFold(refresh, "true"))
	waitOn := l
	if pending != nil {
		waitOn = pending
	}
	wait := h.ListWait
	if wait <= 0 {
		wait = defaultListWait
	}
	if dl, ok := ctx.Deadline(); ok {
		wait = min(wait, max(time.Until(dl)-2*time.Second, 200*time.Millisecond))
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-waitOn.ready:
	case <-timer.C:
	case <-ctx.Done():
		return jsonResp(http.StatusRequestTimeout, apiError{"request cancelled"})
	}
	refreshing := false
	progress := ""
	if pending != nil {
		switch {
		case !pending.finished():
			refreshing = true // keep showing the previous episodes meanwhile
			progress = fmt.Sprintf("%d/%d series", pending.done.Load(), pending.total.Load())
		case pending.err == nil:
			l = pending
		}
	}
	if !l.finished() {
		return h.episodesJSON(episodesResponse{Episodes: []apiEpisode{}, Configured: true, Loading: true,
			Progress: fmt.Sprintf("%d/%d series", l.done.Load(), l.total.Load())})
	}
	if l.err != nil {
		return jsonResp(http.StatusBadGateway, apiError{"could not load episodes from Silo: " + l.err.Error()})
	}
	q := strings.ToLower(strings.TrimSpace(queryValue(req, "q")))
	filter := strings.ToLower(strings.TrimSpace(queryValue(req, "filter")))
	if filter != "missing" && filter != "updated" && filter != "all" {
		filter = "all"
		if strings.EqualFold(queryValue(req, "missing_only"), "true") {
			filter = "missing"
		}
	}
	hist := h.historyStore()
	h.cacheMu.Lock()
	defer h.cacheMu.Unlock()
	out := make([]apiEpisode, 0, len(l.eps))
	missing := 0
	for _, ep := range l.eps {
		if len(ep.Files) == 0 {
			continue // not ripped yet: nothing to take a frame from
		}
		if q != "" {
			code := strings.ToLower(ep.Label())
			if !strings.Contains(strings.ToLower(ep.SeriesTitle), q) && !strings.Contains(strings.ToLower(ep.Title), q) && !strings.Contains(code, q) &&
				!strings.Contains(strings.ToLower(ep.SeriesTitle+" "+code), q) {
				continue
			}
		}
		if !ep.HasEpisodeStill {
			missing++
		}
		he, updated := hist.Get(ep.ContentID)
		switch {
		case filter == "missing" && ep.HasEpisodeStill:
			continue
		case filter == "updated" && !updated:
			continue
		}
		var ah *apiHistory
		if updated {
			ah = &apiHistory{Timestamp: he.Timestamp, Source: he.Source, CLIPScore: he.CLIPScore, UpdatedAt: he.UpdatedAt}
		}
		out = append(out, apiEpisode{History: ah, ContentID: ep.ContentID, SeriesTitle: ep.SeriesTitle, SeasonNumber: ep.SeasonNumber,
			EpisodeNumber: ep.EpisodeNumber, EpisodeNumberEnd: ep.EpisodeNumberEnd, SeriesContentID: ep.SeriesID, FileID: ep.FileID, Label: ep.Label(), Title: ep.Title, HasStill: ep.HasEpisodeStill, StillURL: ep.StillURL,
			ClipQuery: thumb.ClipQuery(ep.SeriesTitle, ep.Title)})
	}
	if filter == "updated" {
		sort.SliceStable(out, func(a, b int) bool {
			ta, _ := time.Parse(time.RFC3339Nano, out[a].History.UpdatedAt)
			tb, _ := time.Parse(time.RFC3339Nano, out[b].History.UpdatedAt)
			return ta.After(tb)
		})
	}
	return h.episodesJSON(episodesResponse{Episodes: out, Total: len(out), Missing: missing, Configured: true, Warnings: l.warnings, SkippedErrors: l.skippedErrs,
		Refreshing: refreshing, Progress: progress})
}

// validContentID rejects ids that could not be a Silo content id.
func validContentID(id string) error {
	if id == "" || len(id) > maxIDLen || strings.ContainsAny(id, "/\\\x00?#") || strings.Contains(id, "..") {
		return errors.New("content_id is invalid")
	}
	return nil
}

// videoPath resolves (and caches) the local file path Silo has for an item.
// It is looked up lazily, only when an episode is opened.
func (h *Handler) videoPath(ctx context.Context, cfg thumb.Config, contentID string) (string, *pluginv1.HandleHTTPResponse) {
	if err := validContentID(contentID); err != nil {
		return "", jsonResp(http.StatusBadRequest, apiError{err.Error()})
	}
	h.pathMu.Lock()
	p := h.paths[contentID]
	h.pathMu.Unlock()
	if p == "" {
		var err error
		if ep, ok := h.episodeMeta(contentID); ok {
			p, err = h.siloClient(cfg).ResolveFilePath(ctx, ep)
		} else {
			p, err = h.siloClient(cfg).GetItemFilePath(ctx, contentID)
		}
		if err != nil {
			status := http.StatusBadGateway
			var ae *silo.APIError
			if errors.As(err, &ae) && ae.Status == http.StatusNotFound {
				status = http.StatusNotFound
			}
			return "", jsonResp(status, apiError{err.Error()})
		}
	}
	if !thumb.IsVideo(p) {
		return "", jsonResp(http.StatusBadGateway, apiError{"Silo returned a file that is not a supported video"})
	}
	if info, err := os.Stat(p); err != nil || !info.Mode().IsRegular() {
		h.pathMu.Lock()
		delete(h.paths, contentID)
		h.pathMu.Unlock()
		return "", jsonResp(http.StatusBadGateway, apiError{"the plugin cannot read " + p + "; make sure that path is mounted into the Silo container"})
	}
	h.pathMu.Lock()
	if h.paths == nil {
		h.paths = map[string]string{}
	}
	h.paths[contentID] = p
	h.pathMu.Unlock()
	return p, nil
}

// GridSize validates a requested grid. 0 defaults to 3; 3/4/5 (or the cell
// counts 9/16/25) are allowed. It returns the edge length.
func GridSize(n int) (int, error) {
	switch n {
	case 0, 3, 9:
		return 3, nil
	case 4, 16:
		return 4, nil
	case 5, 25:
		return 5, nil
	}
	return 0, errors.New("grid must be 3, 4 or 5")
}

type probeRequest struct {
	ContentID string `json:"content_id"`
	Grid      int    `json:"grid"`
}

func decode(body []byte, v any) error {
	if len(body) > maxBody {
		return errors.New("request too large")
	}
	if err := json.Unmarshal(body, v); err != nil {
		return errors.New("invalid JSON body")
	}
	return nil
}

func (h *Handler) generator(cfg thumb.Config) (*thumb.FFmpegGenerator, *pluginv1.HandleHTTPResponse) {
	tools, err := h.tools(cfg)
	if err != nil {
		return nil, jsonResp(http.StatusServiceUnavailable, apiError{err.Error()})
	}
	return &thumb.FFmpegGenerator{Tools: tools, MinPercent: cfg.MinPercent, MaxPercent: cfg.MaxPercent}, nil
}

// timestamps returns n random points, one inside each of n equal slices of
// [min%,max%] of the duration: random, but spread out and already sorted.
func (h *Handler) timestamps(cfg thumb.Config, duration float64, n int) []float64 {
	rnd := h.Rand
	if rnd == nil {
		rnd = rand.Float64
	}
	lo := duration * float64(cfg.MinPercent) / 100
	hi := duration * float64(max(cfg.MaxPercent, cfg.MinPercent)) / 100
	if duration < 2*thumb.FallbackOffsetSeconds {
		lo, hi = 0, duration
	}
	step := (hi - lo) / float64(n)
	out := make([]float64, n)
	for i := range out {
		ts := lo + step*(float64(i)+rnd())
		out[i] = math.Round(math.Min(ts, math.Max(duration-0.5, 0))*1000) / 1000
	}
	return out
}

type probeResponse struct {
	ContentID   string    `json:"content_id"`
	Duration    float64   `json:"duration"`
	Timestamps  []float64 `json:"timestamps"`
	ClipQuery   string    `json:"clip_query"`
	ClipEnabled bool      `json:"clip_enabled"`
	// PreferAnimation: the series is animated and the setting is on, so the UI
	// asks CLIP to separate cartoon frames from live-action ones.
	PreferAnimation bool `json:"prefer_animation"`
}

func (h *Handler) probe(ctx context.Context, body []byte) *pluginv1.HandleHTTPResponse {
	var req probeRequest
	if err := decode(body, &req); err != nil {
		return jsonResp(http.StatusBadRequest, apiError{err.Error()})
	}
	edge, err := GridSize(req.Grid)
	if err != nil {
		return jsonResp(http.StatusBadRequest, apiError{err.Error()})
	}
	cfg := h.config()
	video, bad := h.videoPath(ctx, cfg, req.ContentID)
	if bad != nil {
		return bad
	}
	gen, bad := h.generator(cfg)
	if bad != nil {
		return bad
	}
	duration, err := gen.Duration(ctx, video)
	if err != nil || duration <= 0 {
		return jsonResp(http.StatusBadGateway, apiError{"could not read the video duration (is ffprobe working?)"})
	}
	query := thumb.EpisodeQuery(video)
	prefer := false
	if ep, ok := h.episodeMeta(req.ContentID); ok {
		query = thumb.ClipQuery(ep.SeriesTitle, ep.Title)
		prefer = cfg.PreferAnimation && cfg.ClipEndpoint != "" && silo.IsAnimatedSeries(ep.SeriesGenres)
	}
	return jsonResp(http.StatusOK, probeResponse{
		ContentID: req.ContentID, Duration: duration, Timestamps: h.timestamps(cfg, duration, edge*edge),
		ClipQuery: query, ClipEnabled: cfg.ClipEndpoint != "", PreferAnimation: prefer,
	})
}

type frameRequest struct {
	ContentID string   `json:"content_id"`
	Timestamp *float64 `json:"timestamp"`
}

type frameResponse struct {
	Timestamp    float64 `json:"timestamp"`
	Label        string  `json:"label"`
	ImageDataURL string  `json:"image_data_url"`
	Quality      float64 `json:"quality"`
	Acceptable   bool    `json:"acceptable"`
}

func (h *Handler) frame(ctx context.Context, body []byte) *pluginv1.HandleHTTPResponse {
	var req frameRequest
	if err := decode(body, &req); err != nil {
		return jsonResp(http.StatusBadRequest, apiError{err.Error()})
	}
	if req.Timestamp == nil || math.IsNaN(*req.Timestamp) || math.IsInf(*req.Timestamp, 0) || *req.Timestamp < 0 {
		return jsonResp(http.StatusBadRequest, apiError{"timestamp must be a non-negative number"})
	}
	cfg := h.config()
	video, bad := h.videoPath(ctx, cfg, req.ContentID)
	if bad != nil {
		return bad
	}
	gen, bad := h.generator(cfg)
	if bad != nil {
		return bad
	}
	fctx, cancel := context.WithTimeout(ctx, previewFrameTime)
	defer cancel()
	img, err := gen.PreviewFrame(fctx, video, *req.Timestamp)
	if err != nil {
		if ctx.Err() != nil {
			return jsonResp(http.StatusRequestTimeout, apiError{"request cancelled"})
		}
		return jsonResp(http.StatusBadGateway, apiError{"frame extraction failed: " + err.Error()})
	}
	resp := frameResponse{
		Timestamp:    *req.Timestamp,
		Label:        FormatLabel(*req.Timestamp),
		ImageDataURL: "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(img),
	}
	if q, err := thumb.ScoreJPEG(img); err == nil {
		resp.Quality, resp.Acceptable = q.Score, q.Acceptable
	}
	return jsonResp(http.StatusOK, resp)
}

type rankRequest struct {
	Query           string   `json:"query"`
	Images          []string `json:"images"`
	PreferAnimation bool     `json:"prefer_animation"`
}

type rankResponse struct {
	ClipUsed    bool      `json:"clip_used"`
	Query       string    `json:"query,omitempty"`
	Scores      []float64 `json:"scores"`
	StyleScores []float64 `json:"style_scores,omitempty"`
	IsAnimated  []bool    `json:"is_animated,omitempty"`
	ClipError   string    `json:"clip_error,omitempty"`
}

func (h *Handler) rank(ctx context.Context, body []byte) *pluginv1.HandleHTTPResponse {
	if len(body) > maxRankBody {
		return jsonResp(http.StatusBadRequest, apiError{"request too large"})
	}
	var req rankRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return jsonResp(http.StatusBadRequest, apiError{"invalid JSON body"})
	}
	cfg := h.config()
	if cfg.ClipEndpoint == "" {
		return jsonResp(http.StatusOK, rankResponse{Scores: []float64{}})
	}
	if len(req.Images) == 0 || len(req.Images) > maxRankImages {
		return jsonResp(http.StatusBadRequest, apiError{"images must contain 1-25 items"})
	}
	jpegs := make([][]byte, len(req.Images))
	for i, u := range req.Images {
		b64, ok := strings.CutPrefix(u, "data:image/jpeg;base64,")
		if !ok {
			return jsonResp(http.StatusBadRequest, apiError{"images must be JPEG data URLs"})
		}
		raw, err := base64.StdEncoding.DecodeString(b64)
		if err != nil || len(raw) == 0 {
			return jsonResp(http.StatusBadRequest, apiError{"image is not valid base64"})
		}
		jpegs[i] = raw
	}
	timeout := rankTimeout
	if dl, ok := ctx.Deadline(); ok {
		timeout = min(timeout, time.Until(dl)-2*time.Second)
	}
	if timeout < 500*time.Millisecond {
		return jsonResp(http.StatusOK, rankResponse{Scores: []float64{}, ClipError: "no time left to rank frames with CLIP"})
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	res, err := thumb.RankFramesWithOptions(cctx, cfg.ClipEndpoint, req.Query, jpegs, req.PreferAnimation && cfg.PreferAnimation)
	if err != nil {
		return jsonResp(http.StatusOK, rankResponse{Scores: []float64{}, ClipError: err.Error()})
	}
	return jsonResp(http.StatusOK, rankResponse{ClipUsed: true, Query: req.Query, Scores: res.Scores, StyleScores: res.StyleScores, IsAnimated: res.IsAnimated})
}

// FormatLabel renders seconds as MM:SS (or H:MM:SS past an hour).
func FormatLabel(sec float64) string {
	t := int(sec)
	if t < 0 {
		t = 0
	}
	if t >= 3600 {
		return fmt.Sprintf("%d:%02d:%02d", t/3600, t%3600/60, t%60)
	}
	return fmt.Sprintf("%02d:%02d", t/60, t%60)
}

type saveRequest struct {
	ContentID string   `json:"content_id"`
	Timestamp *float64 `json:"timestamp"`
	ClipScore float64  `json:"clip_score"`
}

type saveResponse struct {
	OK        bool    `json:"ok"`
	ContentID string  `json:"content_id"`
	Timestamp float64 `json:"timestamp"`
	ImageURL  string  `json:"image_url,omitempty"`
}

func (h *Handler) save(ctx context.Context, body []byte) *pluginv1.HandleHTTPResponse {
	var req saveRequest
	if err := decode(body, &req); err != nil {
		return jsonResp(http.StatusBadRequest, apiError{err.Error()})
	}
	if req.Timestamp == nil || math.IsNaN(*req.Timestamp) || math.IsInf(*req.Timestamp, 0) || *req.Timestamp < 0 {
		return jsonResp(http.StatusBadRequest, apiError{"timestamp must be a non-negative number"})
	}
	cfg := h.config()
	video, bad := h.videoPath(ctx, cfg, req.ContentID)
	if bad != nil {
		return bad
	}
	gen, bad := h.generator(cfg)
	if bad != nil {
		return bad
	}
	img, err := gen.ExtractBytes(ctx, video, *req.Timestamp)
	if err != nil {
		return jsonResp(http.StatusInternalServerError, apiError{"could not extract the frame: " + err.Error()})
	}
	applied, err := h.siloClient(cfg).UploadStill(ctx, req.ContentID, img)
	if err != nil {
		return jsonResp(http.StatusBadGateway, apiError{"could not upload the still to Silo: " + err.Error()})
	}
	h.markHasStill(req.ContentID)
	entry := history.Entry{ContentID: req.ContentID, Timestamp: *req.Timestamp, Source: "manual", CLIPScore: req.ClipScore,
		UpdatedAt: time.Now().UTC().Format(time.RFC3339Nano)}
	if ep, ok := h.episodeMeta(req.ContentID); ok {
		entry.SeriesContentID, entry.SeriesTitle, entry.Label, entry.Title = ep.SeriesID, ep.SeriesTitle, ep.Label(), ep.Title
	}
	if herr := h.historyStore().Record(entry); herr != nil {
		slog.Warn("could not record history", "content_id", req.ContentID, "error", herr)
	}
	return jsonResp(http.StatusOK, saveResponse{OK: true, ContentID: req.ContentID, Timestamp: *req.Timestamp, ImageURL: applied.ImageURL})
}

func jsonResp(status int, v any) *pluginv1.HandleHTTPResponse {
	body, err := json.Marshal(v)
	if err != nil {
		status, body = http.StatusInternalServerError, []byte(`{"error":"response encoding failed"}`)
	}
	return &pluginv1.HandleHTTPResponse{StatusCode: int32(status), Body: body, Headers: map[string]string{
		"Content-Type": "application/json; charset=utf-8", "Cache-Control": "no-store",
	}}
}
