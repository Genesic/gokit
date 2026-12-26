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

	"github.com/caarlos0/env/v11"
	"github.com/joho/godotenv"
)

// Load sets variables from files (./.env when none is given), then parses the
// environment into dst, a pointer to a struct with env tags.
//
// A file that does not exist is skipped; one that cannot be read or parsed is
// an error. Variables already set win over the files, and an earlier file
// wins over a later one. The files' variables stay set in the process. A "$"
// in a file is kept as it is: $NAME and ${NAME} are not expanded.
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
	vars, err := godotenv.UnmarshalBytes(bytes.ReplaceAll(data, []byte("$"), []byte(dollar)))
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
