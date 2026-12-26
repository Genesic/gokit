// Package buildinfo tells a program which commit it was built from.
//
// The commit comes from github.com/Genesic/deploy-tool/buildinfo, which
// deploy-tool stamps when it builds a binary and checks before deploying it.
// A program using this package links that one, so it passes the check.
package buildinfo

import (
	"strconv"
	"time"

	deploybuild "github.com/Genesic/deploy-tool/buildinfo"
)

// commit is a variable so the test can set it.
var commit = deploybuild.Commit

var started = strconv.FormatInt(time.Now().Unix(), 36)

// Commit is the full commit, or "" when deploy-tool did not build the program
// (go run, go test, a local go build).
func Commit() string {
	return commit()
}

// Version is the first 12 characters of the commit, for asset URLs (?v=) and
// logs. Without a commit it is "dev-" and the start time, so a local build gets
// a new value on every start and the browser never serves a stale file.
func Version() string {
	if c := commit(); len(c) >= 12 {
		return c[:12]
	}
	return "dev-" + started
}
