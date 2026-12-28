package e2e

import (
	"strings"
	"testing"
)

// The visitor's language: ?lang first, then the lang cookie, then
// Accept-Language by q (aliases and primary parts count), else the default.
func TestI18nMatch(t *testing.T) {
	s := start(t, false)
	for _, c := range []struct {
		query, cookie, accept, want string
	}{
		{"", "", "", "zh-Hant"},
		{"en", "", "zh-TW", "en"},
		{"EN", "", "", "en"},
		{"", "en", "zh-TW", "en"},
		{"xx", "nope", "zh-TW", "zh-Hant"},
		{"", "", "fr;q=0.9, en-GB;q=0.8, zh-TW;q=0.5", "en"}, // en-GB by its primary part, before the less wanted zh-TW
		{"", "", "fr, zh-TW;q=0.8", "zh-Hant"},               // an alias
		{"", "", "fr, en-GB;q=0.8", "en"},
		{"", "", "en;q=0, zh;q=0.1", "zh-Hant"},
		{"", "", "en;q=0, fr", "zh-Hant"}, // q=0: not wanted
		{"", "", "*, en;q=0.5", "en"},
		{"", "", "en;q=0.5, tw", "zh-Hant"},
		{"", "", "en;q=bad, ja", "zh-Hant"},
	} {
		h := []string{"Accept-Language", c.accept}
		if c.cookie != "" {
			h = append(h, "Cookie", "lang="+c.cookie)
		}
		got := s.get(t, "/i18n/greeting?lang="+c.query, h...)
		if code, _, _ := strings.Cut(got, "|"); code != c.want {
			t.Errorf("lang=%q cookie=%q accept=%q: %s, want %s", c.query, c.cookie, c.accept, got, c.want)
		}
	}
	// a header on several lines is one list; Q is q
	for _, h := range [][]string{
		{"Accept-Language", "ja", "Accept-Language", "en"},
		{"Accept-Language", "zh-TW;q=0.1", "Accept-Language", "en"},
		{"Accept-Language", "zh-TW;Q=0.1, en"},
	} {
		if got := s.get(t, "/i18n/greeting", h...); !strings.HasPrefix(got, "en|") {
			t.Errorf("%q: %s, want en", h, got)
		}
	}
}

func TestI18nTexts(t *testing.T) {
	s := start(t, false)
	for path, want := range map[string]string{
		"/i18n/greeting":                 "zh-Hant|zh-Hant|繁體中文|你好",
		"/i18n/greeting?lang=en":         "en|en|English|Hello",
		"/i18n/mail_body?lang=en&name=A": "en|en|English|Hi A, click <link>",
		"/i18n/mail_body?name=小明":        "zh-Hant|zh-Hant|繁體中文|小明 你好，請點 <連結>",
	} {
		if got := s.get(t, path); got != want {
			t.Errorf("%s = %q, want %q", path, got, want)
		}
	}
	for _, path := range []string{"/i18n/nope", "/i18n/mail_body?lang=en"} { // unknown key; {{.name}} with no data
		if resp, body := s.do(t, path); resp.StatusCode != 404 {
			t.Errorf("%s: %d %s, want 404", path, resp.StatusCode, body)
		}
	}
}

// In a page, {{t .Lang "key"}} gives the text, HTML-escaped.
func TestI18nInTemplate(t *testing.T) {
	s := start(t, false)
	if got := s.get(t, "/view/greet?lang=en&name=Ann"); !strings.Contains(got, "<title>Home &amp; help</title>") || !strings.Contains(got, `<p lang="en">Hello, Ann</p>`) {
		t.Errorf("en page: %s", got)
	}
	if got := s.get(t, "/view/greet?name=Ann"); !strings.Contains(got, `<p lang="zh-Hant">你好, Ann</p>`) {
		t.Errorf("default page: %s", got)
	}
}

// A translation set with a key one language lacks, a text that is no template,
// or a value that is not a string stops the site at startup.
func TestI18nBroken(t *testing.T) {
	for name, want := range map[string]string{
		"missing": `en.json lacks "mail_body" (in zh-Hant.json)`,
		"badtmpl": "en.json",
		"notflat": "en.json",
	} {
		_, rec := startFails(t, "", "i18n", "I18N_BROKEN="+name)
		if !strings.Contains(rec.Str("err"), want) {
			t.Errorf("%s: %q, want it to name %s", name, rec.Str("err"), want)
		}
	}
}
