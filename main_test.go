package main

import (
	"context"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Duwaynef/Silo-Missing-Media-Plugin/internal/thumb"
	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
)

type fakeRunner struct {
	started chan struct{}
	release chan struct{}
	calls   int
	ctxErr  error
}

func (f *fakeRunner) Run(ctx context.Context) (thumb.Stats, error) {
	f.calls++
	close(f.started)
	<-f.release
	f.ctxErr = ctx.Err()
	return thumb.Stats{Uploaded: 3}, nil
}

func testServer(f *fakeRunner) *server {
	s := &server{cfg: thumb.DefaultConfig(), base: context.Background()}
	s.cfg.APIKey = "test-key"
	s.newFiller = func(thumb.Config, *slog.Logger) (runner, error) { return f, nil }
	return s
}

func status(t *testing.T, r *pluginv1.RunScheduledTaskResponse) string {
	t.Helper()
	return r.GetOutput().GetFields()["status"].GetStringValue()
}

func TestRunReturnsImmediatelyAndSurvivesCanceledCtx(t *testing.T) {
	f := &fakeRunner{started: make(chan struct{}), release: make(chan struct{})}
	s := testServer(f)
	ctx, cancel := context.WithCancel(context.Background())
	begin := time.Now()
	resp, err := s.Run(ctx, &pluginv1.RunScheduledTaskRequest{TaskKey: "plugin:1:" + taskID})
	cancel()
	if err != nil || status(t, resp) != "started" {
		t.Fatalf("resp=%v err=%v", resp, err)
	}
	if d := time.Since(begin); d > time.Second {
		t.Fatalf("Run took %v", d)
	}
	<-f.started
	if !s.taskStatus().Running {
		t.Fatal("expected running")
	}
	close(f.release)
	deadline := time.Now().Add(2 * time.Second)
	for s.taskStatus().Running && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	st := s.taskStatus()
	if st.Running || st.Uploaded != 3 || st.FinishedAt == "" {
		t.Fatalf("status %+v", st)
	}
	if f.ctxErr != nil {
		t.Fatalf("background ctx was canceled: %v", f.ctxErr)
	}
}

func TestRunWhileRunningIsRejected(t *testing.T) {
	f := &fakeRunner{started: make(chan struct{}), release: make(chan struct{})}
	s := testServer(f)
	if _, err := s.Run(context.Background(), &pluginv1.RunScheduledTaskRequest{}); err != nil {
		t.Fatal(err)
	}
	<-f.started
	resp, err := s.Run(context.Background(), &pluginv1.RunScheduledTaskRequest{TaskKey: taskID})
	if err != nil || status(t, resp) != "already_running" {
		t.Fatalf("resp=%v err=%v", resp, err)
	}
	close(f.release)
	for i := 0; i < 400 && s.taskStatus().Running; i++ {
		time.Sleep(5 * time.Millisecond)
	}
	if f.calls != 1 {
		t.Fatalf("calls=%d", f.calls)
	}
}

func TestKeepalivePingsWhileRunning(t *testing.T) {
	s := &server{keepaliveEvery: 5 * time.Millisecond}
	var n atomic.Int32
	s.ping = func(context.Context) { n.Add(1) }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.keepalive(ctx); close(done) }()
	deadline := time.Now().Add(2 * time.Second)
	for n.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done
	if n.Load() < 2 {
		t.Fatalf("pings = %d", n.Load())
	}
}
