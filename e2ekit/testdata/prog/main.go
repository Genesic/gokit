// Command prog is the program e2ekit's tests run. PROG says what it does.
package main

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	deploybuild "github.com/Genesic/deploy-tool/buildinfo"
)

var stamp = "none" // set with -ldflags

var tagged = false // true in a -tags e2ekit build

func main() {
	switch os.Getenv("PROG") {
	case "serve": // /ping answers 200 after READY_AFTER; /conns counts open connections
		after, _ := time.ParseDuration(os.Getenv("READY_AFTER"))
		ready := time.Now().Add(after)
		fmt.Println("serving")
		fmt.Fprintln(os.Stderr, "on stderr")
		http.HandleFunc("/ping", func(w http.ResponseWriter, r *http.Request) {
			if time.Now().Before(ready) {
				w.WriteHeader(http.StatusServiceUnavailable)
			}
		})
		var open atomic.Int64 // connections not closed yet
		http.HandleFunc("/conns", func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, open.Load())
		})
		srv := &http.Server{Addr: "127.0.0.1:" + os.Getenv("PORT"), ConnState: func(_ net.Conn, s http.ConnState) {
			switch s {
			case http.StateNew:
				open.Add(1)
			case http.StateClosed, http.StateHijacked:
				open.Add(-1)
			}
		}}
		fmt.Fprintln(os.Stderr, srv.ListenAndServe())
		os.Exit(1)
	case "env": // the environment, sorted
		env := os.Environ()
		sort.Strings(env)
		fmt.Println(strings.Join(env, "\n"))
	case "stdin": // whether stdin is a device (a pty, /dev/null), then what it read
		fi, err := os.Stdin.Stat()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		b, _ := io.ReadAll(os.Stdin)
		fmt.Printf("device=%v read=%q\n", fi.Mode()&os.ModeCharDevice != 0, b)
	case "json": // log records, a non-JSON line among them
		fmt.Println(`{"level":"INFO","msg":"start","n":1}`)
		fmt.Println("plain text")
		fmt.Println(`null`)
		fmt.Println(`{"level":"ERROR","msg":"oops","err":"boom"}`)
	case "build":
		fmt.Printf("stamp=%s commit=%s tagged=%v os=%s\n", stamp, deploybuild.Commit(), tagged, runtime.GOOS)
	case "exit": // EXIT_CODE, after a line on each output
		fmt.Println("out line")
		fmt.Fprintln(os.Stderr, "err line")
		code, _ := strconv.Atoi(os.Getenv("EXIT_CODE"))
		os.Exit(code)
	case "long": // a 1 MiB line, then "after", then waits
		fmt.Println(strings.Repeat("x", 1<<20))
		fmt.Println("after")
		time.Sleep(time.Hour)
	case "fork": // a child that keeps this output open; FORK_EXIT=1 then exits
		child := exec.Command(os.Args[0])
		child.Env = append(os.Environ(), "PROG=sleep")
		child.Stdout, child.Stderr = os.Stdout, os.Stderr
		if err := child.Start(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Printf("child=%d\n", child.Process.Pid)
		if os.Getenv("FORK_EXIT") == "1" {
			os.Exit(0)
		}
		time.Sleep(time.Hour)
	case "nonl": // a last line with no newline
		fmt.Print("first\nlast")
	case "sleep":
		time.Sleep(time.Hour)
	default:
		fmt.Fprintln(os.Stderr, "unknown PROG")
		os.Exit(2)
	}
}
