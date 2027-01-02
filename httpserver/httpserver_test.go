package httpserver

import (
	"context"
	"net"
	"net/http"
	"testing"
	"time"
)

func listen(t *testing.T) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return ln
}

func TestShutsDownOnCancel(t *testing.T) {
	ln := listen(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, &http.Server{Handler: http.NotFoundHandler()}, ln) }()

	// The server answers before cancel.
	resp, err := http.Get("http://" + ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve after cancel = %v, want nil", err)
		}
	case <-time.After(ShutdownTimeout + time.Second):
		t.Fatal("Serve did not return after cancel")
	}
	if _, err := http.Get("http://" + ln.Addr().String()); err == nil {
		t.Fatal("server still answers after shutdown")
	}
}

func TestListenErrorIsReturned(t *testing.T) {
	ln := listen(t)
	defer ln.Close()
	if err := ListenAndServe(context.Background(), ln.Addr().String(), http.NotFoundHandler()); err == nil {
		t.Fatal("ListenAndServe on a busy port = nil, want error")
	}
}

// A request in flight when ctx is cancelled still completes: its context is
// detached from ctx and Shutdown waits for it.
func TestFinishesInFlightRequest(t *testing.T) {
	ln := listen(t)
	started := make(chan struct{})
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		select {
		case <-time.After(50 * time.Millisecond):
			w.Write([]byte("ok"))
		case <-r.Context().Done():
			http.Error(w, "cancelled", http.StatusServiceUnavailable)
		}
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, &http.Server{Handler: h}, ln) }()

	type result struct {
		status int
		err    error
	}
	res := make(chan result, 1)
	go func() {
		resp, err := http.Get("http://" + ln.Addr().String())
		if err != nil {
			res <- result{err: err}
			return
		}
		resp.Body.Close()
		res <- result{status: resp.StatusCode}
	}()
	<-started
	cancel()
	r := <-res
	if r.err != nil {
		t.Fatal(r.err)
	}
	if r.status != http.StatusOK {
		t.Fatalf("in-flight request status = %d, want 200", r.status)
	}
	if err := <-done; err != nil {
		t.Fatalf("Serve = %v, want nil", err)
	}
}

// Shutdown gives up after ShutdownTimeout and reports it.
func TestShutdownTimeout(t *testing.T) {
	ln := listen(t)
	started := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
	})
	saved := shutdownTimeout
	shutdownTimeout = 50 * time.Millisecond
	t.Cleanup(func() { shutdownTimeout = saved })
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, &http.Server{Handler: h}, ln) }()
	go http.Get("http://" + ln.Addr().String())
	<-started
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("Serve = nil, want the shutdown deadline error")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not give up after ShutdownTimeout")
	}
}

func TestDefaults(t *testing.T) {
	ln := listen(t)
	srv := &http.Server{Handler: http.NotFoundHandler(), WriteTimeout: time.Minute, IdleTimeout: -1}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := Serve(ctx, srv, ln); err != nil {
		t.Fatal(err)
	}
	if srv.WriteTimeout != time.Minute || srv.IdleTimeout != -1 ||
		srv.ReadHeaderTimeout != DefaultReadHeaderTimeout || srv.ReadTimeout != DefaultReadTimeout {
		t.Fatalf("timeouts = %v %v %v %v", srv.ReadHeaderTimeout, srv.ReadTimeout, srv.WriteTimeout, srv.IdleTimeout)
	}
}

func TestIdleTimeoutOutlastsGoClient(t *testing.T) {
	client := http.DefaultTransport.(*http.Transport).IdleConnTimeout
	if DefaultIdleTimeout <= client {
		t.Fatalf("DefaultIdleTimeout = %v, want more than the Go client's IdleConnTimeout %v", DefaultIdleTimeout, client)
	}
}

func TestMatches(t *testing.T) {
	at := func(ip string, port int) net.Addr { return &net.TCPAddr{IP: net.ParseIP(ip), Port: port} }
	for _, c := range []struct {
		addr string
		got  net.Addr
		ok   bool
	}{
		{":8080", at("::", 8080), true},
		{"127.0.0.1:8080", at("127.0.0.1", 8080), true},
		{":8080", at("0.0.0.0", 8080), true},
		{"0.0.0.0:8080", at("0.0.0.0", 8080), true},
		{"0.0.0.0:8080", at("::", 8080), false}, // :: may be IPv6 only
		{"[::]:8080", at("0.0.0.0", 8080), false},
		{":8080", at("127.0.0.1", 8080), false}, // not every interface
		{"localhost:8080", at("127.0.0.1", 8080), true},
		{"localhost:8080", at("::", 8080), false}, // every interface is not localhost
		{"localhost:8080", at("0.0.0.0", 8080), false},
		{"127.0.0.1:0", at("127.0.0.1", 8080), true},
		{":http", at("::", 80), true},
		{":8080", at("::", 8081), false},
		{"127.0.0.1:8080", at("::", 8080), false},
		{"127.0.0.1:8080", &net.UnixAddr{Name: "/run/x.sock", Net: "unix"}, false},
		{"8080", at("::", 8080), false},
	} {
		if err := matches(c.addr, c.got); (err == nil) != c.ok {
			t.Errorf("matches(%q, %v) = %v, want ok %v", c.addr, c.got, err, c.ok)
		}
	}
}
