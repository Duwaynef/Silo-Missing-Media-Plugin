package history

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestRecordOverwritePersistAndOrder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "history.json")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	must := func(e Entry) {
		t.Helper()
		if err := s.Record(e); err != nil {
			t.Fatal(err)
		}
	}
	must(Entry{ContentID: "a", Label: "S01E01", Source: "auto", Timestamp: 10, CLIPScore: 0.3, UpdatedAt: "2026-01-01T10:00:00Z"})
	must(Entry{ContentID: "b", Label: "S01E02", Source: "auto", UpdatedAt: "2026-01-03T10:00:00Z"})
	must(Entry{ContentID: "c", Label: "S01E03", Source: "manual", UpdatedAt: "2026-01-02T10:00:00Z"})
	must(Entry{ContentID: "a", Label: "S01E01", Source: "manual", Timestamp: 99, UpdatedAt: "2026-01-04T10:00:00Z"}) // auto -> manual
	got, ok := s.Get("a")
	if !ok || got.Source != "manual" || got.Timestamp != 99 || got.CLIPScore != 0 {
		t.Fatalf("overwrite: %+v", got)
	}
	order := func(list []Entry) string {
		out := ""
		for _, e := range list {
			out += e.ContentID
		}
		return out
	}
	if o := order(s.List()); o != "abc" { // a(01-04) b(01-03) c(01-02)
		t.Errorf("order %q", o)
	}
	s2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if o := order(s2.List()); o != "abc" {
		t.Errorf("reload order %q", o)
	}
	if e, _ := s2.Get("a"); e.Source != "manual" || e.Timestamp != 99 {
		t.Errorf("reload: %+v", e)
	}
	if e := (Entry{ContentID: "z"}); s.Record(e) != nil {
		t.Error("record without UpdatedAt")
	}
	if z, _ := s.Get("z"); z.UpdatedAt == "" {
		t.Error("UpdatedAt should be filled in")
	}
	var nilStore *Store
	if nilStore.Record(Entry{ContentID: "x"}) != nil || len(nilStore.List()) != 0 {
		t.Error("nil store must be a no-op")
	}
	if s.Record(Entry{}) == nil {
		t.Error("empty id must fail")
	}
}

func TestCorruptFileStartsEmpty(t *testing.T) {
	path := filepath.Join(t.TempDir(), "h.json")
	if err := writeFile(path, "{not json"); err != nil {
		t.Fatal(err)
	}
	s, err := Open(path)
	if err == nil || s == nil || len(s.List()) != 0 {
		t.Fatalf("corrupt: %v %v", s, err)
	}
	if err := s.Record(Entry{ContentID: "a"}); err != nil {
		t.Fatal(err)
	}
}

func TestConcurrentRecords(t *testing.T) {
	path := filepath.Join(t.TempDir(), "h.json")
	s, _ := Open(path)
	var wg sync.WaitGroup
	for i := 0; i < 30; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = s.Record(Entry{ContentID: fmt.Sprintf("e%d", i%10), Timestamp: float64(i)})
			s.List()
			s.Get("e1")
		}()
	}
	wg.Wait()
	s2, err := Open(path)
	if err != nil || len(s2.List()) != 10 {
		t.Fatalf("%v %d", err, len(s2.List()))
	}
}

func writeFile(path, s string) error { return os.WriteFile(path, []byte(s), 0o644) }

func TestCorruptFileIsBackedUp(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "history.json")
	if err := writeFile(path, "{not json"); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(path); err == nil {
		t.Fatal("want an error for corrupt json")
	}
	matches, _ := filepath.Glob(path + ".corrupt-*")
	if len(matches) != 1 {
		t.Fatalf("backup files: %v", matches)
	}
	if b, _ := os.ReadFile(matches[0]); string(b) != "{not json" {
		t.Errorf("backup content %q", b)
	}
	if _, err := os.Stat(path); err == nil {
		t.Error("corrupt original should have been moved aside")
	}
}
