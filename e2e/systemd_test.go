package e2e

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Genesic/gokit/e2ekit"
)

// activated runs the site as systemd socket activation does: files as fds
// 3, 4, ..., LISTEN_FDS their count, and LISTEN_PID the site's own pid (sh
// sets it to its own, then becomes the site with exec).
func activated(t *testing.T, files []*os.File, env ...string) *site {
	t.Helper()
	env = append(append(e2ekit.BaseEnv(), "LISTEN_FDS="+strconv.Itoa(len(files)), "LISTEN_FDNAMES=web"), env...)
	return newSite(e2ekit.Start(t, e2ekit.Cmd{
		Path: "/bin/sh", Args: []string{"-c", `LISTEN_PID=$$ exec "$0"`, siteBin},
		Env: env, ExtraFiles: files,
	}))
}

func fileOf(t *testing.T, c interface{ File() (*os.File, error) }) *os.File {
	t.Helper()
	f, err := c.File()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

func tcpListener(t *testing.T) *net.TCPListener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	return ln.(*net.TCPListener)
}

// With systemd's socket the site serves on it: a request sent before the
// site started waits and is answered, and the site cannot have opened the
// port itself, since the test still holds it. LISTEN_* are then gone from
// its environment.
func TestSocketActivation(t *testing.T) {
	ln := tcpListener(t)
	addr := ln.Addr().String()
	// The connection is in the listener's backlog once Dial returns.
	early, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer early.Close()
	fmt.Fprint(early, "GET /listen-env HTTP/1.1\r\nHost: site\r\nConnection: close\r\n\r\n")

	s := activated(t, []*os.File{fileOf(t, ln)}, "ADDR="+addr)
	if got := s.out.wait(t, "http server listening").Str("addr"); got != addr {
		t.Errorf("listening on %s, want %s", got, addr)
	}
	early.SetDeadline(time.Now().Add(10 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(early), nil)
	if err != nil {
		t.Fatalf("early request: %v", err)
	}
	if b, err := io.ReadAll(resp.Body); err != nil || string(b) != "||" {
		t.Errorf("early request = %q %v, want \"||\" (LISTEN_* removed)", b, err)
	}
}

// A socket systemd passes that the site cannot serve addr on stops it at
// startup; it does not open a port of its own instead.
func TestSocketActivationRefused(t *testing.T) {
	ln := tcpListener(t)
	addr := ln.Addr().String()
	_, port, _ := net.SplitHostPort(addr)
	other := tcpListener(t)
	lnf := fileOf(t, ln)

	udp, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer udp.Close()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	for _, c := range []struct {
		name  string
		files []*os.File
		addr  string
		err   string
	}{
		{"two sockets", []*os.File{lnf, fileOf(t, other)}, addr, `LISTEN_FDS="2"`},
		{"other port", []*os.File{lnf}, other.Addr().String(), "not on " + other.Addr().String()},
		{"other ip", []*os.File{lnf}, "192.0.2.1:" + port, "not on 192.0.2.1:" + port},
		{"every interface", []*os.File{lnf}, ":" + port, "not on every interface"},
		{"udp", []*os.File{fileOf(t, udp.(*net.UDPConn))}, addr, "udp socket"},
		{"connection (Accept=yes)", []*os.File{fileOf(t, conn.(*net.TCPConn))}, addr, "Accept=yes"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := activated(t, c.files, "ADDR="+c.addr)
			if st := s.exit(t, 5*time.Second); st.ExitCode() != 1 {
				t.Fatalf("exit code = %d, want 1", st.ExitCode())
			}
			if f := s.errOut.wait(t, "app failed"); !strings.Contains(f.Str("err"), c.err) {
				t.Errorf("err = %q, want it to contain %q", f.Str("err"), c.err)
			}
		})
	}
}

// LISTEN_* meant for another process (LISTEN_PID not the site's) are
// ignored: the site opens ADDR itself, and still removes them.
func TestSocketActivationOtherPID(t *testing.T) {
	s := start(t, false, "LISTEN_PID=1", "LISTEN_FDS=1", "LISTEN_FDNAMES=web")
	if got := s.get(t, "/listen-env"); got != "||" {
		t.Errorf("/listen-env = %q, want \"||\"", got)
	}
}
