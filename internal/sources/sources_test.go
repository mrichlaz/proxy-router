package sources

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseSpecs(t *testing.T) {
	specs, err := ParseSpecs("a=https://x/1,https://x/2; b=https://y/1\nc=https://z/1")
	if err != nil {
		t.Fatal(err)
	}
	if len(specs) != 3 || specs[0].Name != "a" || len(specs[0].URLs) != 2 || specs[1].Name != "b" || specs[2].Name != "c" {
		t.Fatalf("unexpected specs: %+v", specs)
	}
	for _, bad := range []string{"", "noequals", "a=", "a=ftp://x", "a=https://x;a=https://y", "a b=https://x"} {
		if _, err := ParseSpecs(bad); err == nil {
			t.Errorf("ParseSpecs(%q) should fail", bad)
		}
	}
	def, err := ParseSpecs(DefaultSources)
	if err != nil {
		t.Fatalf("DefaultSources invalid: %v", err)
	}
	if len(def) != 2 || def[0].Name != "freeharbor" || def[1].Name != "au1rxx" {
		t.Fatalf("DefaultSources: %+v", def)
	}
	if len(def[0].URLs) != 3 || len(def[1].URLs) != 3 {
		t.Fatalf("expected 3 fallback urls per default source: %+v", def)
	}
}

func TestFetchFallbackChain(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/404":
			http.NotFound(w, r)
		case "/ok":
			w.Header().Set("ETag", `"v1"`)
			w.Header().Set("Last-Modified", "Mon, 15 Dec 2026 00:00:00 GMT")
			fmt.Fprint(w, "proxies:\n  - name: a\n")
		}
	}))
	defer srv.Close()
	f := NewFetcher(5 * time.Second)
	res := f.Fetch(context.Background(), []string{srv.URL + "/404", srv.URL + "/ok"}, "", "", "")
	if res.Err != nil {
		t.Fatalf("fetch: %v", res.Err)
	}
	if res.URLUsed != srv.URL+"/ok" || !strings.Contains(string(res.Body), "proxies:") {
		t.Fatalf("wrong result: url=%s body=%q", res.URLUsed, res.Body)
	}
	if res.ETag != `"v1"` || res.LastMod == "" {
		t.Errorf("headers not captured: %q %q", res.ETag, res.LastMod)
	}
	if len(res.Attempts) != 2 {
		t.Errorf("want 2 attempts recorded, got %v", res.Attempts)
	}
}

func TestFetchConditionalNotModified(t *testing.T) {
	var gotINM, gotIMS atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotINM.Store(r.Header.Get("If-None-Match"))
		gotIMS.Store(r.Header.Get("If-Modified-Since"))
		if r.Header.Get("If-None-Match") == `"etag-1"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"etag-1"`)
		fmt.Fprint(w, "proxies: []\n")
	}))
	defer srv.Close()
	f := NewFetcher(5 * time.Second)
	// Conditional headers are only sent for the URL that produced the body.
	res := f.Fetch(context.Background(), []string{srv.URL + "/a"}, srv.URL+"/a", `"etag-1"`, "Mon, 15 Dec 2026 00:00:00 GMT")
	if res.Err != nil || !res.NotModified {
		t.Fatalf("want NotModified, got err=%v notModified=%v", res.Err, res.NotModified)
	}
	if gotINM.Load() != `"etag-1"` {
		t.Errorf("If-None-Match not sent: %v", gotINM.Load())
	}
	if gotIMS.Load() != "Mon, 15 Dec 2026 00:00:00 GMT" {
		t.Errorf("If-Modified-Since not sent: %v", gotIMS.Load())
	}
	// A different previous URL must not receive conditional headers.
	res2 := f.Fetch(context.Background(), []string{srv.URL + "/b"}, srv.URL+"/a", `"etag-1"`, "")
	if res2.Err != nil || res2.NotModified {
		t.Fatalf("unexpected: %+v", res2)
	}
	if gotINM.Load() != "" {
		t.Errorf("If-None-Match leaked to another url: %v", gotINM.Load())
	}
}

func TestFetchGithubContentsEnvelope(t *testing.T) {
	yaml := "proxies:\n  - name: from-api\n"
	env := fmt.Sprintf(`{"name":"clash.yaml","encoding":"base64","content":%q}`, base64.StdEncoding.EncodeToString([]byte(yaml)))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		fmt.Fprint(w, env)
	}))
	defer srv.Close()
	f := NewFetcher(5 * time.Second)
	res := f.Fetch(context.Background(), []string{srv.URL + "/contents/clash.yaml"}, "", "", "")
	if res.Err != nil {
		t.Fatalf("fetch: %v", res.Err)
	}
	if string(res.Body) != yaml {
		t.Errorf("decoded body = %q, want %q", res.Body, yaml)
	}
}

func TestFetchGithubAPIErrorFallsThrough(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api" {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"message":"API rate limit exceeded"}`)
			return
		}
		fmt.Fprint(w, "proxies:\n  - name: fallback\n")
	}))
	defer srv.Close()
	f := NewFetcher(5 * time.Second)
	res := f.Fetch(context.Background(), []string{srv.URL + "/api", srv.URL + "/raw"}, "", "", "")
	if res.Err != nil {
		t.Fatalf("fetch: %v", res.Err)
	}
	if res.URLUsed != srv.URL+"/raw" || !strings.Contains(string(res.Body), "fallback") {
		t.Fatalf("expected fallback url, got %s %q", res.URLUsed, res.Body)
	}
}

func TestFetchRetries5xx(t *testing.T) {
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if n.Add(1) == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		fmt.Fprint(w, "proxies:\n  - name: ok\n")
	}))
	defer srv.Close()
	f := NewFetcher(5 * time.Second)
	f.RetryDelay = 10 * time.Millisecond
	res := f.Fetch(context.Background(), []string{srv.URL}, "", "", "")
	if res.Err != nil {
		t.Fatalf("fetch: %v", res.Err)
	}
	if n.Load() != 2 {
		t.Errorf("want 2 requests (1 retry), got %d", n.Load())
	}
}

func TestFetchAllFail(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer srv.Close()
	f := NewFetcher(5 * time.Second)
	res := f.Fetch(context.Background(), []string{srv.URL + "/a", srv.URL + "/b", srv.URL + "/c"}, "", "", "")
	if res.Err == nil {
		t.Fatal("expected error when all urls fail")
	}
	if len(res.Attempts) != 3 {
		t.Errorf("want 3 attempts, got %v", res.Attempts)
	}
	if !strings.Contains(res.Err.Error(), "HTTP 404") {
		t.Errorf("error should mention 404: %v", res.Err)
	}
}
