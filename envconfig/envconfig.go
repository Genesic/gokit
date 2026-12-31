// Package envconfig fills a config struct from the environment, seeded from
// .env files.
//
//	type config struct {
//		Addr string `env:"ADDR" envDefault:"127.0.0.1:8080"`
//		DSN  string `env:"DSN,required"`
//	}
//	var cfg config
//	err := envconfig.Load(&cfg)                      // ./.env if present
//	err := envconfig.Load(&cfg, ".env", ".env_local") // host secrets, then dev defaults
//
// Tags are those of github.com/caarlos0/env. Errors never quote a file's
// lines or a variable's value, which may be a password.
package envconfig

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"unicode"

	"github.com/caarlos0/env/v11"
	"github.com/joho/godotenv"
)

// Load sets variables from files (./.env when none is given), then parses the
// environment into dst, a pointer to a struct with env tags.
//
// A file that does not exist is skipped; one that cannot be read or parsed is
// an error. Variables already set win over the files, and an earlier file
// wins over a later one. The files' variables stay set in the process. A "$"
// in a file is kept as it is: $NAME and ${NAME} are not expanded. In a value
// without quotes, the first # after a space or tab starts a comment.
//
// If ENV_PATH is set, that file is loaded in place of files and must exist.
func Load(dst any, files ...string) error {
	if p := os.Getenv("ENV_PATH"); p != "" {
		if err := loadFile(p); err != nil {
			return err
		}
		return parse(dst)
	}
	if len(files) == 0 {
		files = []string{".env"}
	}
	for _, f := range files {
		if err := loadFile(f); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return parse(dst)
}

// dollar stands in for "$" while godotenv parses a file, so that a value such
// as pa$S1word is not expanded (godotenv would make it "paword").
const dollar = "\uE000"

// loadFile sets the file's variables that are not set yet. godotenv's syntax
// errors quote the line, so they are replaced.
func loadFile(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("envconfig: %w", err)
	}
	if bytes.Contains(data, []byte(dollar)) {
		return fmt.Errorf("envconfig: %s: holds U+E000 (line not shown)", path)
	}
	vars, err := godotenv.UnmarshalBytes(cutComments(bytes.ReplaceAll(data, []byte("$"), []byte(dollar))))
	if err != nil {
		return fmt.Errorf("envconfig: %s: syntax error (line not shown)", path)
	}
	for k, v := range vars {
		if _, ok := os.LookupEnv(k); !ok {
			if err := os.Setenv(k, strings.ReplaceAll(v, dollar, "$")); err != nil {
				return fmt.Errorf("envconfig: %s: set %s: %w", path, k, err)
			}
		}
	}
	return nil
}

// cutComments removes the comment from each value without quotes. godotenv
// (v1.5.1) takes the last " #" on the line as the comment's start, so
// "info # see #1" reads "info # see", and none when the value starts with #,
// so "= # unset" reads "# unset". It walks the file as godotenv does; on
// anything godotenv rejects it keeps the rest as it is, for godotenv to report.
func cutComments(src []byte) []byte {
	src = bytes.ReplaceAll(src, []byte("\r\n"), []byte("\n"))
	var out []byte
	take := func(n int) { out, src = append(out, src[:n]...), src[n:] }
	for {
		i := bytes.IndexFunc(src, func(r rune) bool { return !unicode.IsSpace(r) })
		if i < 0 {
			break
		}
		if src[i] == '#' { // a comment line
			n := bytes.IndexByte(src[i:], '\n')
			if n < 0 {
				break
			}
			take(i + n)
			continue
		}
		eq := bytes.IndexAny(src[i:], "=:")
		if eq < 0 || bytes.IndexByte(src[i:i+eq], '\n') >= 0 {
			break
		}
		take(i + eq + 1)
		v := bytes.TrimLeftFunc(src, isSpace)
		if len(v) > 0 && (v[0] == '"' || v[0] == '\'') {
			end := -1
			for j := 1; j < len(v); j++ {
				if v[j] == v[0] && v[j-1] != '\\' {
					end = j
					break
				}
			}
			if end < 0 {
				break
			}
			take(len(src) - len(v) + end + 1)
			continue
		}
		eol := bytes.IndexAny(src, "\r\n")
		if eol < 0 {
			eol = len(src)
		}
		line, prev := src[:eol], rune(0)
		for j, r := range string(line) {
			if r == '#' && isSpace(prev) {
				line = line[:j]
				break
			}
			prev = r
		}
		out, src = append(out, bytes.TrimRightFunc(line, isSpace)...), src[eol:]
	}
	return append(out, src...)
}

// isSpace is godotenv's: white space other than a line break.
func isSpace(r rune) bool {
	switch r {
	case '\t', '\v', '\f', '\r', ' ', 0x85, 0xA0:
		return true
	}
	return false
}

// parse runs env.Parse, keeping only errors known not to quote a value.
func parse(dst any) error {
	err := env.Parse(dst)
	if err == nil {
		return nil
	}
	var agg env.AggregateError
	if !errors.As(err, &agg) {
		return fmt.Errorf("envconfig: %w", safe(err))
	}
	errs := make([]error, len(agg.Errors))
	for i, e := range agg.Errors {
		errs[i] = safe(e)
	}
	return fmt.Errorf("envconfig: %w", errors.Join(errs...))
}

// safe returns err if its type is known to name only keys, fields, types or
// files; a value that does not parse is reported by field; anything else,
// such as an error type a later env release adds, is replaced.
func safe(err error) error {
	var pe env.ParseError
	if errors.As(err, &pe) {
		return fmt.Errorf("field %s: cannot parse as %s (value not shown)", pe.Name, pe.Type)
	}
	var fe env.LoadFileContentError
	if errors.As(err, &fe) {
		return fmt.Errorf("%s: cannot read the file it names (path not shown)", fe.Key)
	}
	switch err.(type) {
	case env.VarIsNotSetError, env.EmptyVarError, env.NoParserError,
		env.NoSupportedTagOptionError, env.NotStructPtrError:
		return err
	}
	return errors.New("invalid setting (details not shown)")
}
