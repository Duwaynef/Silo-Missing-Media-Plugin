package thumb

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestClipRankURL(t *testing.T) {
	for in, want := range map[string]string{
		"http://h:8099":      "http://h:8099/rank",
		"http://h:8099/":     "http://h:8099/rank",
		"http://h:8099/rank": "http://h:8099/rank",
		"http://h:8099/x/y":  "http://h:8099/x/y",
		" https://h/ ":       "https://h/rank",
	} {
		if got, err := ClipRankURL(in); err != nil || got != want {
			t.Errorf("ClipRankURL(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "h:8099", "ftp://h/rank", "http://"} {
		if _, err := ClipRankURL(bad); err == nil {
			t.Errorf("%q should be rejected", bad)
		}
	}
}

func TestRankFrames(t *testing.T) {
	var gotPath string
	var gotReq struct {
		Query  string   `json:"query"`
		Images []string `json:"images"`
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		if r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/json" {
			http.Error(w, "bad", 400)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&gotReq)
		_, _ = w.Write([]byte(`{"scores":[0.25,0.75]}`))
	}))
	defer srv.Close()
	imgs := [][]byte{[]byte("one"), []byte("two")}
	for _, ep := range []string{srv.URL, srv.URL + "/", srv.URL + "/rank"} {
		scores, err := RankFrames(context.Background(), ep, "canoe", imgs)
		if err != nil || len(scores) != 2 || scores[1] != 0.75 {
			t.Fatalf("%s: %v %v", ep, scores, err)
		}
		if gotPath != "/rank" || gotReq.Query != "canoe" || len(gotReq.Images) != 2 {
			t.Errorf("request: path=%s %+v", gotPath, gotReq)
		}
	}
	if b, _ := base64.StdEncoding.DecodeString(gotReq.Images[0]); string(b) != "one" {
		t.Errorf("image encoding: %q", gotReq.Images[0])
	}
}

func TestRankFramesErrors(t *testing.T) {
	handler := func(status int, body string, delay time.Duration) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			time.Sleep(delay)
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
		}))
	}
	imgs := [][]byte{[]byte("a"), []byte("b")}
	cases := map[string]struct {
		srv  *httptest.Server
		want string
	}{
		"status":   {handler(500, "model not ready", 0), "HTTP 500"},
		"json":     {handler(200, "{nope", 0), "not valid JSON"},
		"mismatch": {handler(200, `{"scores":[0.1]}`, 0), "1 scores for 2 images"},
	}
	for name, c := range cases {
		_, err := RankFrames(context.Background(), c.srv.URL, "q", imgs)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", name, err)
		}
		c.srv.Close()
	}
	slow := handler(200, `{"scores":[1,2]}`, 2*time.Second)
	defer slow.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := RankFrames(ctx, slow.URL, "q", imgs); err == nil || time.Since(start) > time.Second {
		t.Errorf("timeout: %v after %v", err, time.Since(start))
	}
	if _, err := RankFrames(context.Background(), "http://127.0.0.1:1/rank", "q", imgs); err == nil {
		t.Error("connection refused should error")
	}
	if _, err := RankFrames(context.Background(), "http://x", "q", nil); err == nil {
		t.Error("empty image list should error")
	}
}

func decodeJSON(r *http.Request, v any) error { return json.NewDecoder(r.Body).Decode(v) }

func TestRankFramesWithOptionsPreferAnimation(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = map[string]any{}
		_ = json.NewDecoder(r.Body).Decode(&got)
		if got["prefer_animation"] == true {
			_, _ = w.Write([]byte(`{"scores":[0.2,0.6],"style_scores":[-0.05,0.07],"is_animated":[false,true],"ranked_indices":[1,0]}`))
			return
		}
		_, _ = w.Write([]byte(`{"scores":[0.2,0.6],"ranked_indices":[1,0]}`))
	}))
	defer srv.Close()
	imgs := [][]byte{[]byte("a"), []byte("b")}
	r, err := RankFramesWithOptions(context.Background(), srv.URL, "q", imgs, true)
	if err != nil || got["prefer_animation"] != true || len(r.IsAnimated) != 2 || r.IsAnimated[0] || !r.IsAnimated[1] ||
		r.StyleScores[1] != 0.07 || r.RankedIndices[0] != 1 || r.Scores[1] != 0.6 {
		t.Fatalf("%+v %v %v", r, err, got)
	}
	r, err = RankFramesWithOptions(context.Background(), srv.URL, "q", imgs, false)
	if err != nil || got["prefer_animation"] != nil || r.IsAnimated != nil || len(r.Scores) != 2 {
		t.Fatalf("plain: %+v %v %v", r, err, got)
	}
	if sc, err := RankFrames(context.Background(), srv.URL, "q", imgs); err != nil || len(sc) != 2 {
		t.Errorf("wrapper: %v %v", sc, err)
	}
}
