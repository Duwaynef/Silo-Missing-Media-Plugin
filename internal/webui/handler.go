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
	"math"
	"math/rand/v2"
	"net/http"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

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
	PreviewPath  = "/missing-media/api/preview"
	SavePath     = "/missing-media/api/save"
	ProbePath    = "/missing-media/api/probe"
	FramePath    = "/missing-media/api/frame"
	RankPath     = "/missing-media/api/rank"
)

const (
	maxEpisodes      = 5000
	previewWorkers   = 6
	previewFrameTime = 30 * time.Second
	defaultBudget    = 8 * time.Second
	defaultCacheTTL  = 2 * time.Minute
	deadlineMargin   = 2 * time.Second
	clipTimeout      = 4 * time.Second
	hardDeadline     = 9 * time.Second
	maxBody          = 64 << 10
	maxRankBody      = 16 << 20
	maxRankImages    = 25
	rankTimeout      = 7 * time.Second
)

// Handler implements the plugin's HTTP routes.
type Handler struct {
	// Config returns the current plugin configuration.
	Config func() thumb.Config
	// Tools resolves ffmpeg/ffprobe; defaults to thumb.ResolveTools.
	Tools func(thumb.Config) (thumb.Tools, error)
	// Rand returns a float in [0,1); defaults to math/rand/v2.
	Rand func() float64

	// PreviewBudget bounds how long a preview batch may run before it returns
	// the frames finished so far (default 8s; shortened to stay 2s inside the
	// request deadline when there is one).
	PreviewBudget time.Duration
	// CacheTTL is how long the episode list is cached (default 2 minutes;
	// negative disables caching).
	CacheTTL time.Duration

	mu   sync.Mutex
	csrf map[int]string

	cacheMu   sync.Mutex
	cacheKey  string
	cacheAt   time.Time
	cacheEps  []thumb.Episode
	cacheTrnc bool
}

func (h *Handler) cacheTTL() time.Duration {
	if h.CacheTTL == 0 {
		return defaultCacheTTL
	}
	return h.CacheTTL
}

func (h *Handler) invalidateCache() {
	h.cacheMu.Lock()
	h.cacheEps, h.cacheKey = nil, ""
	h.cacheMu.Unlock()
}

func (h *Handler) listEpisodes(ctx context.Context, cfg thumb.Config, refresh bool) ([]thumb.Episode, bool, bool, error) {
	key := strings.Join(cfg.MediaPaths, "\n")
	ttl := h.cacheTTL()
	h.cacheMu.Lock()
	if !refresh && ttl > 0 && h.cacheEps != nil && h.cacheKey == key && time.Since(h.cacheAt) < ttl {
		eps, trunc := h.cacheEps, h.cacheTrnc
		h.cacheMu.Unlock()
		return eps, trunc, true, nil
	}
	h.cacheMu.Unlock()
	eps, trunc, err := thumb.ListEpisodes(ctx, cfg, maxEpisodes)
	if err != nil {
		return nil, false, false, err
	}
	if eps == nil {
		eps = []thumb.Episode{}
	}
	if ttl > 0 {
		h.cacheMu.Lock()
		h.cacheKey, h.cacheAt, h.cacheEps, h.cacheTrnc = key, time.Now(), eps, trunc
		h.cacheMu.Unlock()
	}
	return eps, trunc, false, nil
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
	case method == http.MethodPost && path == PreviewPath:
		return h.preview(ctx, req.GetBody())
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

type episodesResponse struct {
	Episodes   []thumb.Episode `json:"episodes"`
	Total      int             `json:"total"`
	Missing    int             `json:"missing"`
	Truncated  bool            `json:"truncated"`
	Configured bool            `json:"configured"`
	Cached     bool            `json:"cached"`
}

func (h *Handler) episodes(ctx context.Context, req *pluginv1.HandleHTTPRequest) *pluginv1.HandleHTTPResponse {
	cfg := h.config()
	if len(cfg.MediaPaths) == 0 {
		return jsonResp(http.StatusOK, episodesResponse{Episodes: []thumb.Episode{}, Configured: false})
	}
	refresh := queryValue(req, "refresh")
	all, truncated, cached, err := h.listEpisodes(ctx, cfg, refresh == "1" || strings.EqualFold(refresh, "true"))
	if err != nil {
		return jsonResp(http.StatusInternalServerError, apiError{"scan failed: " + err.Error()})
	}
	q := strings.ToLower(strings.TrimSpace(queryValue(req, "q")))
	missingOnly := strings.EqualFold(queryValue(req, "missing_only"), "true")
	out := make([]thumb.Episode, 0, len(all))
	missing := 0
	for _, ep := range all {
		if q != "" && !strings.Contains(strings.ToLower(ep.Show+"/"+ep.Filename), q) {
			continue
		}
		if !ep.HasThumb {
			missing++
		} else if missingOnly {
			continue
		}
		out = append(out, ep)
	}
	return jsonResp(http.StatusOK, episodesResponse{Episodes: out, Total: len(out), Missing: missing, Truncated: truncated, Configured: true, Cached: cached})
}

// ResolveVideo validates that videoPath, after Clean and EvalSymlinks, is a
// video file strictly inside one of the media roots and returns its resolved
// path.
func ResolveVideo(videoPath string, roots []string) (string, error) {
	if strings.TrimSpace(videoPath) == "" || strings.ContainsRune(videoPath, 0) {
		return "", errors.New("video_path is required")
	}
	clean := filepath.Clean(videoPath)
	if !filepath.IsAbs(clean) {
		return "", errors.New("video_path must be an absolute path")
	}
	if !thumb.IsVideo(clean) {
		return "", errors.New("video_path is not a supported video file")
	}
	real, err := filepath.EvalSymlinks(clean)
	if err != nil {
		return "", errors.New("video file not found")
	}
	if !thumb.IsVideo(real) {
		return "", errors.New("video_path is not a supported video file")
	}
	for _, root := range roots {
		rr, err := filepath.EvalSymlinks(filepath.Clean(root))
		if err != nil {
			continue
		}
		rel, err := filepath.Rel(rr, real)
		if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		return real, nil
	}
	return "", errors.New("video_path is outside the configured media paths")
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

type previewRequest struct {
	VideoPath string `json:"video_path"`
	Grid      int    `json:"grid"`
}

type previewFrame struct {
	Timestamp    float64 `json:"timestamp"`
	Label        string  `json:"label"`
	ImageDataURL string  `json:"image_data_url"`
	Score        float64 `json:"score"`
}

type previewResponse struct {
	VideoPath string         `json:"video_path"`
	Duration  float64        `json:"duration"`
	Frames    []previewFrame `json:"frames"`
	Partial   bool           `json:"partial,omitempty"`
	ClipUsed  bool           `json:"clip_used"`
	ClipQuery string         `json:"clip_query,omitempty"`
	ClipError string         `json:"clip_error,omitempty"`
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

func (h *Handler) preview(ctx context.Context, body []byte) *pluginv1.HandleHTTPResponse {
	var req previewRequest
	if err := decode(body, &req); err != nil {
		return jsonResp(http.StatusBadRequest, apiError{err.Error()})
	}
	edge, err := GridSize(req.Grid)
	if err != nil {
		return jsonResp(http.StatusBadRequest, apiError{err.Error()})
	}
	cfg := h.config()
	video, err := ResolveVideo(req.VideoPath, cfg.MediaPaths)
	if err != nil {
		return jsonResp(http.StatusBadRequest, apiError{err.Error()})
	}
	gen, bad := h.generator(cfg)
	if bad != nil {
		return bad
	}
	duration, err := gen.Duration(ctx, video)
	if err != nil || duration <= 0 {
		return jsonResp(http.StatusBadGateway, apiError{"could not read the video duration (is ffprobe working?)"})
	}

	n := edge * edge
	tss := h.timestamps(cfg, duration, n)
	start := time.Now()
	frames := make([]previewFrame, n)
	raw := make([][]byte, n)
	for i := range frames {
		frames[i].Timestamp = tss[i]
		frames[i].Label = FormatLabel(tss[i])
	}

	budget := h.PreviewBudget
	if budget <= 0 {
		budget = defaultBudget
	}
	if dl, ok := ctx.Deadline(); ok {
		if left := time.Until(dl) - deadlineMargin; left < budget {
			budget = max(left, 500*time.Millisecond)
		}
	}
	bctx, bcancel := context.WithTimeout(ctx, budget)
	defer bcancel()
	gctx, cancel := context.WithCancel(bctx)
	defer cancel()
	sem := make(chan struct{}, previewWorkers)
	var wg sync.WaitGroup
	var errOnce sync.Once
	var firstErr error
	for i := range frames {
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-gctx.Done():
				return
			}
			fctx, fcancel := context.WithTimeout(gctx, previewFrameTime)
			defer fcancel()
			img, err := gen.PreviewFrame(fctx, video, frames[i].Timestamp)
			if err != nil {
				if gctx.Err() == nil { // a real failure, not the soft deadline
					errOnce.Do(func() { firstErr = err; cancel() })
				}
				return
			}
			raw[i] = img
			frames[i].ImageDataURL = "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(img)
		}()
	}
	wg.Wait()
	if ctx.Err() != nil {
		return jsonResp(http.StatusRequestTimeout, apiError{"request cancelled"})
	}
	if firstErr != nil {
		return jsonResp(http.StatusBadGateway, apiError{"preview failed: " + firstErr.Error()})
	}
	type item struct {
		f   previewFrame
		raw []byte
		acc bool
	}
	var items []item
	for i, f := range frames {
		if f.ImageDataURL == "" {
			continue
		}
		it := item{f: f, raw: raw[i]}
		if q, err := thumb.ScoreJPEG(raw[i]); err == nil {
			it.f.Score, it.acc = q.Score, q.Acceptable
		}
		items = append(items, it)
	}
	if len(items) == 0 {
		return jsonResp(http.StatusGatewayTimeout, apiError{"no preview frame finished in time; the storage may be spinning up or slow, try again"})
	}
	resp := previewResponse{VideoPath: filepath.Clean(req.VideoPath), Duration: duration, Partial: len(items) < len(frames)}

	if cfg.ClipEndpoint != "" {
		query := thumb.EpisodeQuery(video)
		resp.ClipQuery = query
		hardEnd := start.Add(hardDeadline)
		if dl, ok := ctx.Deadline(); ok && dl.Before(hardEnd) {
			hardEnd = dl
		}
		timeout := min(clipTimeout, time.Until(hardEnd)-300*time.Millisecond)
		if timeout < 300*time.Millisecond {
			resp.ClipError = "no time left to rank frames with CLIP"
		} else {
			cctx, ccancel := context.WithTimeout(ctx, timeout)
			jpegs := make([][]byte, len(items))
			for i, it := range items {
				jpegs[i] = it.raw
			}
			scores, err := thumb.RankFrames(cctx, cfg.ClipEndpoint, query, jpegs)
			ccancel()
			if err != nil {
				resp.ClipError = err.Error()
			} else {
				resp.ClipUsed = true
				for i := range items {
					items[i].f.Score = scores[i]
				}
				sort.SliceStable(items, func(a, b int) bool { return items[a].f.Score > items[b].f.Score })
			}
		}
	}
	if !resp.ClipUsed && cfg.QualityFilter {
		// Best-looking frames first; unacceptable ones sink. Stable, so ties stay chronological.
		sort.SliceStable(items, func(a, b int) bool {
			if items[a].acc != items[b].acc {
				return items[a].acc
			}
			return items[a].f.Score > items[b].f.Score
		})
	}
	resp.Frames = make([]previewFrame, len(items))
	for i, it := range items {
		resp.Frames[i] = it.f
	}
	return jsonResp(http.StatusOK, resp)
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
	VideoPath   string    `json:"video_path"`
	Duration    float64   `json:"duration"`
	Timestamps  []float64 `json:"timestamps"`
	ClipQuery   string    `json:"clip_query"`
	ClipEnabled bool      `json:"clip_enabled"`
}

func (h *Handler) probe(ctx context.Context, body []byte) *pluginv1.HandleHTTPResponse {
	var req previewRequest
	if err := decode(body, &req); err != nil {
		return jsonResp(http.StatusBadRequest, apiError{err.Error()})
	}
	edge, err := GridSize(req.Grid)
	if err != nil {
		return jsonResp(http.StatusBadRequest, apiError{err.Error()})
	}
	cfg := h.config()
	video, err := ResolveVideo(req.VideoPath, cfg.MediaPaths)
	if err != nil {
		return jsonResp(http.StatusBadRequest, apiError{err.Error()})
	}
	gen, bad := h.generator(cfg)
	if bad != nil {
		return bad
	}
	duration, err := gen.Duration(ctx, video)
	if err != nil || duration <= 0 {
		return jsonResp(http.StatusBadGateway, apiError{"could not read the video duration (is ffprobe working?)"})
	}
	return jsonResp(http.StatusOK, probeResponse{
		VideoPath:   filepath.Clean(req.VideoPath),
		Duration:    duration,
		Timestamps:  h.timestamps(cfg, duration, edge*edge),
		ClipQuery:   thumb.EpisodeQuery(video),
		ClipEnabled: cfg.ClipEndpoint != "",
	})
}

type frameRequest struct {
	VideoPath string   `json:"video_path"`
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
	video, err := ResolveVideo(req.VideoPath, cfg.MediaPaths)
	if err != nil {
		return jsonResp(http.StatusBadRequest, apiError{err.Error()})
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
	Query  string   `json:"query"`
	Images []string `json:"images"`
}

type rankResponse struct {
	ClipUsed  bool      `json:"clip_used"`
	Query     string    `json:"query,omitempty"`
	Scores    []float64 `json:"scores"`
	ClipError string    `json:"clip_error,omitempty"`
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
	scores, err := thumb.RankFrames(cctx, cfg.ClipEndpoint, req.Query, jpegs)
	if err != nil {
		return jsonResp(http.StatusOK, rankResponse{Scores: []float64{}, ClipError: err.Error()})
	}
	return jsonResp(http.StatusOK, rankResponse{ClipUsed: true, Query: req.Query, Scores: scores})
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
	VideoPath string   `json:"video_path"`
	Timestamp *float64 `json:"timestamp"`
}

type saveResponse struct {
	OK        bool    `json:"ok"`
	ThumbPath string  `json:"thumb_path"`
	Timestamp float64 `json:"timestamp"`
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
	video, err := ResolveVideo(req.VideoPath, cfg.MediaPaths)
	if err != nil {
		return jsonResp(http.StatusBadRequest, apiError{err.Error()})
	}
	gen, bad := h.generator(cfg)
	if bad != nil {
		return bad
	}
	dest := thumb.ThumbPath(video, cfg.ThumbSuffix)
	if err := gen.ExtractFrame(ctx, video, dest, *req.Timestamp); err != nil {
		return jsonResp(http.StatusInternalServerError, apiError{"could not save thumbnail: " + err.Error()})
	}
	h.invalidateCache()
	return jsonResp(http.StatusOK, saveResponse{OK: true, ThumbPath: dest, Timestamp: *req.Timestamp})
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
