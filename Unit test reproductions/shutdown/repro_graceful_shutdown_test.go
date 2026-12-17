package cmd

// Repro: SIGTERM does not drain in-flight HTTP requests.
//
// Real lakeFS code under test: gracefulShutdown (cmd/lakefs/cmd/run.go), called
// exactly as runCmd calls it: with the context returned by
// signal.NotifyContext(..., SIGINT, SIGTERM) and an *http.Server.
//
// Test scaffolding: a plain http.Server with one slow handler (stands in for
// a long upload/commit), a real SIGTERM delivered to this test process (caught
// by signal.NotifyContext, so the test process does not die), and a
// server.Close() after gracefulShutdown returns, which stands in for what
// happens in lakefs run after gracefulShutdown returns: the deferred
// catalog/kv Close() calls run and main() returns, killing every connection.

import (
	"context"
	"io"
	"net"
	"net/http"
	"os/signal"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func TestReproGracefulShutdownDrainsInFlightRequest(t *testing.T) {
	const handlerDuration = 2 * time.Second // well under gracefulShutdownTimeout (30s)

	handlerStarted := make(chan struct{})
	var handlerFinished atomic.Bool
	srv := &http.Server{
		ReadHeaderTimeout: time.Minute,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			close(handlerStarted)
			time.Sleep(handlerDuration)
			handlerFinished.Store(true)
			_, _ = io.WriteString(w, "done")
		}),
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()

	// Same as runCmd: ctx, stop := signal.NotifyContext(cmd.Context(), SIGINT, SIGTERM)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	type result struct {
		status int
		body   string
		err    error
	}
	resCh := make(chan result, 1)
	go func() {
		resp, err := http.Get("http://" + ln.Addr().String() + "/")
		if err != nil {
			resCh <- result{err: err}
			return
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		resCh <- result{status: resp.StatusCode, body: string(b), err: err}
	}()
	<-handlerStarted

	// Deliver SIGTERM the way kubelet/systemd/docker stop does.
	start := time.Now()
	if err := syscall.Kill(syscall.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	gracefulShutdown(ctx, srv) // real lakeFS code
	elapsed := time.Since(start)
	finishedBeforeReturn := handlerFinished.Load()

	// lakefs run: after gracefulShutdown returns, deferred Close()s run and the
	// process exits, dropping any still-open connection. Model that.
	_ = srv.Close()

	r := <-resCh
	t.Logf("gracefulShutdown returned after %v; in-flight handler finished before return: %v; client: status=%d body=%q err=%v",
		elapsed, finishedBeforeReturn, r.status, r.body, r.err)

	if !finishedBeforeReturn {
		t.Errorf("gracefulShutdown returned after %v while a request was still in flight (needed ~%v, timeout is %v): server did not drain",
			elapsed, handlerDuration, gracefulShutdownTimeout)
	}
	if r.err != nil || r.status != http.StatusOK || r.body != "done" {
		t.Errorf("in-flight request was not completed: status=%d body=%q err=%v", r.status, r.body, r.err)
	}
}
