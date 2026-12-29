package webui

import (
	"testing"
	"time"

	"github.com/Duwaynef/Silo-Missing-Media-Plugin/internal/silo"
	"github.com/Duwaynef/Silo-Missing-Media-Plugin/internal/thumb"
)

func TestRefreshKeepsPreviousEpisodesUntilSwap(t *testing.T) {
	cfg := thumb.DefaultConfig()
	cfg.APIKey = "k"
	cfg.SiloOrigin = "http://127.0.0.1:1" // unreachable: the refresh crawl fails
	h := &Handler{}
	old := &episodeLoad{key: loadKey(cfg), ready: make(chan struct{}), at: time.Now().Add(-time.Hour),
		eps: []silo.Episode{{ContentID: "e1"}}}
	close(old.ready)
	h.cur = old

	cur, pending := h.ensureLoad(cfg, true)
	if cur != old || pending == nil {
		t.Fatalf("refresh must keep serving the finished crawl: cur=%p old=%p pending=%v", cur, old, pending)
	}
	if h.cur != old {
		t.Fatal("previous crawl must not be wiped while the refresh runs")
	}
	<-pending.ready
	cur, _ = h.ensureLoad(cfg, false)
	if cur != old || len(cur.eps) != 1 {
		t.Fatalf("a failed refresh must keep the previous episodes: %+v", cur)
	}

	// A successful refresh is swapped in atomically once finished.
	fresh := &episodeLoad{key: loadKey(cfg), ready: make(chan struct{}), at: time.Now(), eps: []silo.Episode{{ContentID: "e1"}, {ContentID: "e2"}}}
	close(fresh.ready)
	h.cacheMu.Lock()
	h.next = fresh
	h.cacheMu.Unlock()
	cur, _ = h.ensureLoad(cfg, false)
	if cur != fresh {
		t.Fatalf("finished refresh should replace the list, got %+v", cur)
	}
}
