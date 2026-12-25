package main

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestLangRoundTrip(t *testing.T) {
	for _, href := range []string{
		"http://h/opds",
		"http://h/opds/authors/letter?p=%D0%90",
		"http://h/opds/search?q={searchTerms}",
	} {
		with := withLang(href, "ru,und")
		if with == href {
			t.Errorf("withLang(%q) added nothing", href)
		}
		if got := withoutLang(with, "ru,und"); got != href {
			t.Errorf("round trip of %q = %q", href, got)
		}
	}
	own := "http://h/opds?lang=fr"
	if got := withLang(own, "ru"); got != own {
		t.Errorf("withLang replaced the URL's own language: %q", got)
	}
	if got := withoutLang(own, "ru"); got != own {
		t.Errorf("withoutLang removed someone else's language: %q", got)
	}
}

// A server that rejects unknown parameters must still be browsable.
func TestFeedRetriesWithoutLang(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Has("lang") {
			http.Error(w, "bad parameter", http.StatusBadRequest)
			return
		}
		w.Write([]byte(`<feed xmlns="http://www.w3.org/2005/Atom"><title>ok</title></feed>`))
	}))
	defer upstream.Close()

	setup := httptest.NewRecorder()
	handleConfig(setup, httptest.NewRequest("POST", "/api/config", strings.NewReader(`{"url":"`+upstream.URL+`"}`)))
	req := httptest.NewRequest("GET", "/api/feed?lang=ru&url="+url.QueryEscape(upstream.URL), nil)
	req.AddCookie(setup.Result().Cookies()[0])
	rec := httptest.NewRecorder()
	handleFeed(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"title":"ok"`) {
		t.Fatalf("got %d %s", rec.Code, rec.Body)
	}
}

func TestBlankPasswordKeepsStoredOne(t *testing.T) {
	post := func(body string, prev *http.Cookie) (*Config, *http.Cookie) {
		req := httptest.NewRequest("POST", "/api/config", strings.NewReader(body))
		if prev != nil {
			req.AddCookie(prev)
		}
		rec := httptest.NewRecorder()
		handleConfig(rec, req)
		c := rec.Result().Cookies()[0]
		check := httptest.NewRequest("GET", "/", nil)
		check.AddCookie(c)
		return getConfig(check), c
	}
	_, c := post(`{"url":"http://a","username":"u","password":"p"}`, nil)
	if cfg, _ := post(`{"url":"http://a","username":"u"}`, c); cfg.Password != "p" {
		t.Errorf("same server and user: password lost")
	}
	if cfg, _ := post(`{"url":"http://b","username":"u"}`, c); cfg.Password != "" {
		t.Errorf("password sent to a different server")
	}
}

func TestMimeToFormatKindle(t *testing.T) {
	for mime, want := range map[string]string{
		"application/x-mobipocket-ebook":     "MOBI",
		"application/vnd.amazon.mobi8-ebook": "AZW3",
		"application/x-mobi8-ebook":          "AZW3",
	} {
		if got := mimeToFormat(mime); got != want {
			t.Errorf("mimeToFormat(%q) = %q, want %q", mime, got, want)
		}
	}
}
