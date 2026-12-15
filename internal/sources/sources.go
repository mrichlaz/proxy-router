// Package sources fetches Clash subscription documents with a fallback URL
// chain, conditional GET and retries.
package sources

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// DefaultSources is used when SOURCES is unset. Each entry is
// name=primaryURL,fallbackURL,... and entries are separated by ';'.
const DefaultSources = "freeharbor=https://raw.githubusercontent.com/Leechuihui/FreeHarbor/main/clients/clash.yaml,https://github.com/Leechuihui/FreeHarbor/raw/main/clients/clash.yaml,https://api.github.com/repos/Leechuihui/FreeHarbor/contents/clients/clash.yaml;" +
	"au1rxx=https://raw.githubusercontent.com/Au1rxx/free-vpn-subscriptions/main/output/clash.yaml,https://github.com/Au1rxx/free-vpn-subscriptions/raw/main/output/clash.yaml,https://api.github.com/repos/Au1rxx/free-vpn-subscriptions/contents/output/clash.yaml"

// Spec is one named source and its ordered fallback URLs.
type Spec struct {
	Name string
	URLs []string
}

// ParseSpecs parses SOURCES: entries separated by ';' or newlines, each
// "name=url1,url2,...".
func ParseSpecs(s string) ([]Spec, error) {
	var out []Spec
	seen := map[string]bool{}
	entries := strings.FieldsFunc(s, func(r rune) bool { return r == ';' || r == '\n' })
	for _, e := range entries {
		e = strings.TrimSpace(e)
		if e == "" || strings.HasPrefix(e, "#") {
			continue
		}
		name, rest, ok := strings.Cut(e, "=")
		if !ok {
			return nil, fmt.Errorf("source %q: expected name=url[,url...]", e)
		}
		name = strings.TrimSpace(name)
		if name == "" || strings.ContainsAny(name, " \t,/") {
			return nil, fmt.Errorf("source %q: invalid name", e)
		}
		if seen[name] {
			return nil, fmt.Errorf("source %q: duplicate name", name)
		}
		seen[name] = true
		var urls []string
		for _, u := range strings.Split(rest, ",") {
			u = strings.TrimSpace(u)
			if u == "" {
				continue
			}
			if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
				return nil, fmt.Errorf("source %q: url %q is not http(s)", name, u)
			}
			urls = append(urls, u)
		}
		if len(urls) == 0 {
			return nil, fmt.Errorf("source %q: no urls", name)
		}
		out = append(out, Spec{Name: name, URLs: urls})
	}
	if len(out) == 0 {
		return nil, errors.New("no sources configured")
	}
	return out, nil
}

// Result is the outcome of one source fetch.
type Result struct {
	NotModified bool
	Body        []byte
	URLUsed     string
	ETag        string
	LastMod     string
	Err         error
	Attempts    []string // per-URL outcome trail for logs and /status
}

// Fetcher performs conditional GETs with retries.
type Fetcher struct {
	Client     *http.Client
	MaxRetries int           // attempts per URL (default 2)
	RetryDelay time.Duration // default 1s
	MaxBody    int64         // default 32 MiB
}

// NewFetcher returns a Fetcher with sane defaults.
func NewFetcher(timeout time.Duration) *Fetcher {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	return &Fetcher{
		Client:     &http.Client{Timeout: timeout},
		MaxRetries: 2,
		RetryDelay: time.Second,
		MaxBody:    32 << 20,
	}
}

// Fetch walks the URL chain in order. Conditional headers are only sent for
// prevURL (the URL that produced the cached body). A 304 returns NotModified.
// The first URL that yields a 200 with a body wins; if a URL returns 200 but
// the body is empty the next URL is tried.
func (f *Fetcher) Fetch(ctx context.Context, urls []string, prevURL, prevETag, prevLastMod string) Result {
	res := Result{}
	var errs []string
	retries := f.MaxRetries
	if retries < 1 {
		retries = 1
	}
	delay := f.RetryDelay
	if delay <= 0 {
		delay = time.Second
	}
	for _, u := range urls {
		for attempt := 1; attempt <= retries; attempt++ {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
			if err != nil {
				errs = append(errs, fmt.Sprintf("%s: %v", u, err))
				res.Attempts = append(res.Attempts, fmt.Sprintf("%s -> bad request", u))
				break
			}
			req.Header.Set("User-Agent", "proxy-router/1.0")
			if u == prevURL {
				if prevETag != "" {
					req.Header.Set("If-None-Match", prevETag)
				}
				if prevLastMod != "" {
					req.Header.Set("If-Modified-Since", prevLastMod)
				}
			}
			resp, err := f.Client.Do(req)
			if err != nil {
				errs = append(errs, fmt.Sprintf("%s: %v", u, err))
				res.Attempts = append(res.Attempts, fmt.Sprintf("%s -> %v", u, err))
				if attempt < retries && !sleepCtx(ctx, delay) {
					return res
				}
				continue
			}
			body, readErr := io.ReadAll(io.LimitReader(resp.Body, f.MaxBody+1))
			resp.Body.Close()
			if resp.StatusCode == http.StatusNotModified {
				res.NotModified = true
				res.URLUsed = u
				res.ETag = prevETag
				res.LastMod = prevLastMod
				res.Attempts = append(res.Attempts, fmt.Sprintf("%s -> 304", u))
				return res
			}
			if resp.StatusCode == http.StatusOK && readErr == nil && len(body) > 0 {
				decoded, derr := decodeBody(body, resp.Header.Get("Content-Type"))
				if derr == nil && len(decoded) > 0 {
					res.Body = decoded
					res.URLUsed = u
					res.ETag = resp.Header.Get("ETag")
					res.LastMod = resp.Header.Get("Last-Modified")
					res.Attempts = append(res.Attempts, fmt.Sprintf("%s -> 200 (%d bytes)", u, len(decoded)))
					return res
				}
				errs = append(errs, fmt.Sprintf("%s: %v", u, derr))
				res.Attempts = append(res.Attempts, fmt.Sprintf("%s -> 200 undecodable", u))
				break
			}
			msg := fmt.Sprintf("%s: HTTP %d", u, resp.StatusCode)
			if readErr != nil {
				msg = fmt.Sprintf("%s: read: %v", u, readErr)
			}
			errs = append(errs, msg)
			res.Attempts = append(res.Attempts, fmt.Sprintf("%s -> HTTP %d", u, resp.StatusCode))
			if (resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests) && attempt < retries {
				if !sleepCtx(ctx, delay) {
					res.Err = ctx.Err()
					return res
				}
				continue
			}
			break // 4xx: try the next URL, no retry
		}
	}
	res.Err = fmt.Errorf("all %d urls failed: %s", len(urls), strings.Join(errs, "; "))
	return res
}

// decodeBody unwraps the GitHub contents API JSON envelope ({"content": "<base64>"})
// when present; otherwise returns the body unchanged.
func decodeBody(body []byte, contentType string) ([]byte, error) {
	trimmed := strings.TrimSpace(string(body[:min(len(body), 64)]))
	isJSON := strings.Contains(contentType, "json") || strings.HasPrefix(trimmed, "{")
	if !isJSON {
		return body, nil
	}
	var env struct {
		Content  string `json:"content"`
		Encoding string `json:"encoding"`
		Message  string `json:"message"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		// Not a JSON envelope (a Clash YAML would not start with '{'); treat as raw.
		return body, nil
	}
	if env.Content == "" {
		if env.Message != "" {
			return nil, fmt.Errorf("api error: %s", env.Message)
		}
		return nil, errors.New("json body has no content field")
	}
	if env.Encoding != "" && env.Encoding != "base64" {
		return nil, fmt.Errorf("unsupported encoding %q", env.Encoding)
	}
	clean := strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == ' ' || r == '\t' {
			return -1
		}
		return r
	}, env.Content)
	out, err := base64.StdEncoding.DecodeString(clean)
	if err != nil {
		return nil, fmt.Errorf("base64: %w", err)
	}
	return out, nil
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
