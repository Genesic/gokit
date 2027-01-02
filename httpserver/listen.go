package httpserver

import (
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"sync"
)

// listenMu makes one Listen at a time take LISTEN_*: two servers started
// together must not both take systemd's socket.
var listenMu sync.Mutex

// listenFDsStart is the first file descriptor systemd passes (SD_LISTEN_FDS_START).
const listenFDsStart = 3

// Listen returns the TCP listener to serve addr on. Started by systemd socket
// activation (a .socket unit with Accept=no), it is the socket systemd passed:
// systemd holds the port while the service restarts, so connections made
// then wait instead of being refused. Otherwise it is net.Listen("tcp", addr),
// so the same program runs under systemd, locally and in tests.
//
// systemd's socket counts when LISTEN_PID is this process and LISTEN_FDS is
// set. It must be one TCP listening socket on addr's port (unless that is 0)
// and, when addr's host is an IP, on that IP; anything else is an error, not
// a fallback to a port of its own. Listen removes LISTEN_PID, LISTEN_FDS and
// LISTEN_FDNAMES from the environment, so a program it starts does not take
// them as its own. Only the first Listen in a process gets the socket; later
// ones call net.Listen, so a program with several servers listens for the
// one systemd serves first, before starting the others.
func Listen(addr string) (net.Listener, error) {
	listenMu.Lock()
	defer listenMu.Unlock()
	pid, fds := os.Getenv("LISTEN_PID"), os.Getenv("LISTEN_FDS")
	for _, k := range []string{"LISTEN_PID", "LISTEN_FDS", "LISTEN_FDNAMES"} {
		os.Unsetenv(k)
	}
	if pid != strconv.Itoa(os.Getpid()) || fds == "" {
		return net.Listen("tcp", addr)
	}
	if fds != "1" {
		return nil, fmt.Errorf("httpserver: systemd passed LISTEN_FDS=%q sockets, want 1", fds)
	}
	f := os.NewFile(listenFDsStart, "systemd socket")
	defer f.Close() // the listener has its own copy
	ln, err := systemdListener(f, addr)
	if err != nil {
		return nil, fmt.Errorf("httpserver: systemd socket: %w", err)
	}
	return ln, nil
}

// systemdListener is the listener on f, checked to serve addr.
func systemdListener(f *os.File, addr string) (net.Listener, error) {
	c, err := net.FileConn(f) // to see both ends: FileListener also takes a connection
	if err != nil {
		return nil, err
	}
	local, remote := c.LocalAddr(), c.RemoteAddr()
	c.Close()
	if remote != nil {
		return nil, errors.New("a connection, not a listening socket (Accept=yes?)")
	}
	if err := matches(addr, local); err != nil {
		return nil, err
	}
	return net.FileListener(f)
}

// matches reports whether a listener on got serves addr as net.Listen would:
// got is TCP, on addr's port unless that is 0, and on addr's host. No host
// means every interface, so got's IP must be unspecified; a host name must
// resolve to got's IP, so a socket on every interface does not pass for
// localhost. 0.0.0.0 and :: differ: either may take only its own family.
func matches(addr string, got net.Addr) error {
	ta, ok := got.(*net.TCPAddr)
	if !ok {
		return fmt.Errorf("%s socket %s, want TCP", got.Network(), got)
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	p, err := net.LookupPort("tcp", port)
	if err != nil {
		return err
	}
	if p != 0 && p != ta.Port {
		return fmt.Errorf("listens on %s, not on %s", ta, addr)
	}
	if host == "" {
		if ta.IP.IsUnspecified() {
			return nil
		}
		return fmt.Errorf("listens on %s, not on every interface as %s", ta, addr)
	}
	ips := []net.IP{net.ParseIP(host)}
	if ips[0] == nil {
		if ips, err = net.LookupIP(host); err != nil {
			return err
		}
	}
	for _, ip := range ips {
		if ip.Equal(ta.IP) {
			return nil
		}
	}
	return fmt.Errorf("listens on %s, not on %s", ta, addr)
}
