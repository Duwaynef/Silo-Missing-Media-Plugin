package thumb

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const clipDefaultTimeout = 30 * time.Second

// ClipRankURL turns a user supplied endpoint into the /rank URL: a bare base
// URL (empty or "/" path) gets "/rank" appended, anything else is kept as-is.
func ClipRankURL(endpoint string) (string, error) {
	endpoint = strings.TrimSpace(endpoint)
	u, err := url.Parse(endpoint)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("invalid clip_endpoint %q: want http(s)://host:port[/rank]", endpoint)
	}
	if u.Path == "" || u.Path == "/" {
		u.Path = "/rank"
	}
	return u.String(), nil
}

// RankResult is the sidecar's answer. StyleScores, IsAnimated are only set when
// prefer_animation was requested (and the sidecar supports it).
type RankResult struct {
	Scores        []float64
	StyleScores   []float64
	IsAnimated    []bool
	RankedIndices []int
}

// RankFrames asks a CLIP sidecar how well each JPEG matches query. It returns
// one similarity score per image, in order. ctx bounds the whole call; without
// a deadline a 30 s limit applies.
func RankFrames(ctx context.Context, endpoint, query string, jpegs [][]byte) ([]float64, error) {
	r, err := RankFramesWithOptions(ctx, endpoint, query, jpegs, false)
	if err != nil {
		return nil, err
	}
	return r.Scores, nil
}

// RankFramesWithOptions is RankFrames plus the optional cartoon-vs-live-action
// probe (preferAnimation).
func RankFramesWithOptions(ctx context.Context, endpoint, query string, jpegs [][]byte, preferAnimation bool) (RankResult, error) {
	var zero RankResult
	target, err := ClipRankURL(endpoint)
	if err != nil {
		return zero, err
	}
	if len(jpegs) == 0 {
		return zero, errors.New("no images to rank")
	}
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, clipDefaultTimeout)
		defer cancel()
	}
	images := make([]string, len(jpegs))
	for i, j := range jpegs {
		images[i] = base64.StdEncoding.EncodeToString(j)
	}
	body, err := json.Marshal(struct {
		Query           string   `json:"query"`
		Images          []string `json:"images"`
		PreferAnimation bool     `json:"prefer_animation,omitempty"`
	}{query, images, preferAnimation})
	if err != nil {
		return zero, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return zero, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return zero, fmt.Errorf("clip request: %w", ctx.Err())
		}
		return zero, fmt.Errorf("clip request: %w", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return zero, fmt.Errorf("clip response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		msg := strings.TrimSpace(string(data))
		if len(msg) > 200 {
			msg = msg[:200]
		}
		return zero, fmt.Errorf("clip sidecar returned HTTP %d: %s", resp.StatusCode, msg)
	}
	var out struct {
		Scores        []float64 `json:"scores"`
		StyleScores   []float64 `json:"style_scores"`
		IsAnimated    []bool    `json:"is_animated"`
		RankedIndices []int     `json:"ranked_indices"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return zero, fmt.Errorf("clip response is not valid JSON: %w", err)
	}
	if len(out.Scores) != len(jpegs) {
		return zero, fmt.Errorf("clip returned %d scores for %d images", len(out.Scores), len(jpegs))
	}
	res := RankResult{Scores: out.Scores, RankedIndices: out.RankedIndices}
	if len(out.IsAnimated) == len(jpegs) && len(out.StyleScores) == len(jpegs) {
		res.StyleScores, res.IsAnimated = out.StyleScores, out.IsAnimated
	}
	return res, nil
}
