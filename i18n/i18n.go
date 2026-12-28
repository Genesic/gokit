// Package i18n holds a site's translations: one flat JSON file of key to text
// per language, the same keys in each (checked at startup), and picks a
// visitor's language from what the request offers.
//
//	cat, err := i18n.Load(files, "i18n", // i18n/zh-Hant.json, i18n/en.json
//		i18n.Lang{Code: "zh-Hant", Name: "繁體中文", Aliases: []string{"zh-TW", "zh"}}, // the first is the default
//		i18n.Lang{Code: "en", Name: "English"})
//	lang := cat.Match(r.PathValue("lang"), cookie, i18n.AcceptLanguage(r.Header.Values("Accept-Language")...)...)
//	text, err := cat.T(lang, "title")                                  // in templates: Funcs{"t": cat.T}, {{t .Lang "title"}}
//	body, err := cat.Format(lang, "mail_body", map[string]any{"url": u}) // a text with {{.url}}
package i18n

import (
	"cmp"
	"encoding/json"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"strconv"
	"strings"
	"text/template"
)

// Lang is one language of a Catalog.
type Lang struct {
	Code    string   // its file is <Code>.json; Match returns it
	HTML    string   // for <html lang>; default Code
	Name    string   // for a language menu
	Aliases []string // other tags Match takes for it, as "zh-TW"
}

// Catalog is a site's translations. It is safe for concurrent use.
type Catalog struct {
	langs []Lang
	tags  map[string]int // lower-case code or alias -> index in langs
	texts []map[string]message
}

type message struct {
	text string
	tmpl *template.Template // if text holds {{
}

// Load reads <dir>/<Code>.json for each lang from fsys (dir "." for the top).
// The first lang is the default. It fails if a file is missing or not a flat
// object of strings, if any file lacks a key another has, if a text with {{
// does not parse as a text/template, or if two langs share a code or alias.
func Load(fsys fs.FS, dir string, langs ...Lang) (*Catalog, error) {
	if len(langs) == 0 {
		return nil, fmt.Errorf("i18n: no languages")
	}
	c := &Catalog{tags: map[string]int{}}
	for i, l := range langs {
		l.HTML = cmp.Or(l.HTML, l.Code)
		for _, tag := range append([]string{l.Code}, l.Aliases...) {
			t := strings.ToLower(tag)
			if j, dup := c.tags[t]; dup {
				return nil, fmt.Errorf("i18n: %q is both %s and %s", tag, langs[j].Code, l.Code)
			}
			c.tags[t] = i
		}
		texts, err := load(fsys, path.Join(dir, l.Code+".json"))
		if err != nil {
			return nil, err
		}
		c.langs = append(c.langs, l)
		c.texts = append(c.texts, texts)
	}
	var problems []string
	for i, texts := range c.texts {
		for j, other := range c.texts {
			if missing := missingKeys(texts, other); i != j && len(missing) > 0 {
				problems = append(problems, fmt.Sprintf("%s.json lacks %s (in %s.json)", c.langs[i].Code, strings.Join(missing, ", "), c.langs[j].Code))
			}
		}
	}
	if len(problems) > 0 {
		return nil, fmt.Errorf("i18n: %s", strings.Join(problems, "; "))
	}
	return c, nil
}

func load(fsys fs.FS, name string) (map[string]message, error) {
	b, err := fs.ReadFile(fsys, name)
	if err != nil {
		return nil, fmt.Errorf("i18n: %w", err)
	}
	var raw map[string]string
	if err := json.Unmarshal(b, &raw); err != nil {
		return nil, fmt.Errorf("i18n: %s: %w", name, err)
	}
	texts := make(map[string]message, len(raw))
	for k, v := range raw {
		m := message{text: v}
		if strings.Contains(v, "{{") {
			if m.tmpl, err = template.New(k).Option("missingkey=error").Parse(v); err != nil {
				return nil, fmt.Errorf("i18n: %s: %w", name, err)
			}
		}
		texts[k] = m
	}
	return texts, nil
}

// missingKeys returns, sorted, the keys of b that a lacks, at most 5 and "...".
func missingKeys(a, b map[string]message) []string {
	var ks []string
	for k := range b {
		if _, ok := a[k]; !ok {
			ks = append(ks, strconv.Quote(k))
		}
	}
	slices.Sort(ks)
	if len(ks) > 5 {
		ks = append(ks[:5], "...")
	}
	return ks
}

// Default returns the first language given to Load.
func (c *Catalog) Default() Lang { return c.langs[0] }

// Langs returns the languages in the order given to Load.
func (c *Catalog) Langs() []Lang { return slices.Clone(c.langs) }

// Lang returns the language of code.
func (c *Catalog) Lang(code string) (Lang, bool) {
	i, ok := c.index(code)
	if !ok {
		return Lang{}, false
	}
	return c.langs[i], true
}

// index returns the index of the language whose code is code, in any case
// (an alias is not a code).
func (c *Catalog) index(code string) (int, bool) {
	i, ok := c.tags[strings.ToLower(code)]
	return i, ok && strings.EqualFold(c.langs[i].Code, code)
}

// Match returns the code of the language of the first tag that is a code or
// alias in any letter case, or whose primary part is ("en" for "en-GB"); the
// default's code if none is. Tags go in order of preference, as
// AcceptLanguage gives them.
func (c *Catalog) Match(tags ...string) string {
	for _, tag := range tags {
		if i, ok := c.tags[strings.ToLower(tag)]; ok {
			return c.langs[i].Code
		}
		if base, _, cut := strings.Cut(tag, "-"); cut {
			if i, ok := c.tags[strings.ToLower(base)]; ok {
				return c.langs[i].Code
			}
		}
	}
	return c.langs[0].Code
}

// AcceptLanguage returns the tags of an Accept-Language header, most wanted
// first (by q, then order), leaving out those with q=0. Pass every line of
// the header (r.Header.Values), as a client may split it; q is read in any
// case.
func AcceptLanguage(lines ...string) []string {
	type tq struct {
		tag string
		q   float64
	}
	var tqs []tq
	for part := range strings.SplitSeq(strings.Join(lines, ","), ",") {
		tag, params, _ := strings.Cut(part, ";")
		tag = strings.TrimSpace(tag)
		q := 1.0
		if v, ok := strings.CutPrefix(strings.ToLower(strings.TrimSpace(params)), "q="); ok {
			var err error
			if q, err = strconv.ParseFloat(strings.TrimSpace(v), 64); err != nil {
				continue
			}
		}
		if tag != "" && q > 0 {
			tqs = append(tqs, tq{tag, q})
		}
	}
	slices.SortStableFunc(tqs, func(a, b tq) int { return cmp.Compare(b.q, a.q) })
	tags := make([]string, len(tqs))
	for i, t := range tqs {
		tags[i] = t.tag
	}
	return tags
}

// T returns the text of key in lang, a code Match returned. A text with {{
// is rendered with no data. It fails for an unknown lang or key.
func (c *Catalog) T(lang, key string) (string, error) {
	return c.Format(lang, key, nil)
}

// Format returns the text of key in lang, rendered with data if it holds {{
// (text/template; a missing field is an error).
func (c *Catalog) Format(lang, key string, data any) (string, error) {
	i, ok := c.index(lang)
	if !ok {
		return "", fmt.Errorf("i18n: unknown language %q", lang)
	}
	m, ok := c.texts[i][key]
	if !ok {
		return "", fmt.Errorf("i18n: unknown key %q", key)
	}
	if m.tmpl == nil {
		return m.text, nil
	}
	var b strings.Builder
	if err := m.tmpl.Execute(&b, data); err != nil {
		return "", fmt.Errorf("i18n: %s %s: %w", lang, key, err)
	}
	return b.String(), nil
}
