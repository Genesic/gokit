// Command minify writes a copy of a directory with its JavaScript and CSS
// files minified (see package assets), for sites whose assets nginx serves:
//
//	go run github.com/Genesic/gokit/cmd/minify -o dist/assets assets
//
// Other files are copied as they are. A file that does not parse stops it with
// exit status 1, naming the file, and leaves no output directory. Symlinks are
// not supported. The output directory must not exist, nor lie inside DIR.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/Genesic/gokit/assets"
)

func main() {
	out := flag.String("o", "", "output directory; must not exist")
	flag.Usage = func() {
		fmt.Fprintln(flag.CommandLine.Output(), "usage: minify -o OUT DIR")
		flag.PrintDefaults()
	}
	flag.Parse()
	if *out == "" || flag.NArg() != 1 {
		flag.Usage()
		os.Exit(2)
	}
	if err := run(flag.Arg(0), *out); err != nil {
		fmt.Fprintln(os.Stderr, "minify:", err)
		os.Exit(1)
	}
}

// run writes the copy to a temporary directory next to out and renames it
// into place, so a failure leaves nothing behind.
func run(src, out string) error {
	out = filepath.Clean(out) // "dist/" would put the temp dir inside out
	absSrc, err := filepath.Abs(src)
	if err != nil {
		return err
	}
	absOut, err := filepath.Abs(out)
	if err != nil {
		return err
	}
	if rel, err := filepath.Rel(absSrc, absOut); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("%s is inside %s", out, src)
	}
	if _, err := os.Stat(out); err == nil {
		return fmt.Errorf("%s already exists", out)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	min, err := assets.Minify(os.DirFS(src))
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(filepath.Dir(out), ".minify-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	if err := os.CopyFS(tmp, min); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0o755); err != nil {
		return err
	}
	return os.Rename(tmp, out)
}
