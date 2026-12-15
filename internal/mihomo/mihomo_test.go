package mihomo

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestClientOperations(t *testing.T) {
	var gotSecret, gotReloadPath, gotSelect string
	var gotForce string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotSecret = r.Header.Get("Authorization")
		p := r.URL.EscapedPath()
		switch {
		case p == "/version":
			fmt.Fprint(w, `{"version":"v1.19.35"}`)
		case strings.HasPrefix(p, "/proxies/") && strings.HasSuffix(p, "/delay"):
			raw := strings.TrimSuffix(strings.TrimPrefix(p, "/proxies/"), "/delay")
			name, _ := url.PathUnescape(raw)
			if name != "src/node one" {
				w.WriteHeader(http.StatusGatewayTimeout)
				fmt.Fprint(w, `{"message":"timeout"}`)
				return
			}
			if r.URL.Query().Get("timeout") != "5000" || r.URL.Query().Get("url") == "" {
				t.Errorf("delay query wrong: %s", r.URL.RawQuery)
			}
			fmt.Fprint(w, `{"delay":142}`)
		case r.Method == http.MethodPut && p == "/proxies/ROUTER":
			var b struct {
				Name string `json:"name"`
			}
			_ = json.NewDecoder(r.Body).Decode(&b)
			gotSelect = b.Name
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && p == "/proxies/ROUTER":
			fmt.Fprint(w, `{"name":"ROUTER","type":"Selector","now":"src/node one","all":["src/node one"]}`)
		case r.Method == http.MethodPut && p == "/configs":
			gotForce = r.URL.Query().Get("force")
			var b struct {
				Path string `json:"path"`
			}
			_ = json.NewDecoder(r.Body).Decode(&b)
			gotReloadPath = b.Path
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := NewClient(strings.TrimPrefix(srv.URL, "http://"), "sekret")
	ctx := context.Background()
	if v, err := c.Version(ctx); err != nil || v != "v1.19.35" {
		t.Fatalf("Version: %q %v", v, err)
	}
	if gotSecret != "Bearer sekret" {
		t.Errorf("secret header not sent: %q", gotSecret)
	}
	d, err := c.Delay(ctx, "src/node one", "https://api.ipify.org", 5000)
	if err != nil || d != 142 {
		t.Fatalf("Delay: %d %v", d, err)
	}
	if _, err := c.Delay(ctx, "other", "https://api.ipify.org", 5000); err == nil {
		t.Error("expected error for failing node")
	}
	if err := c.Select(ctx, "ROUTER", "src/node one"); err != nil {
		t.Fatalf("Select: %v", err)
	}
	if gotSelect != "src/node one" {
		t.Errorf("select body = %q", gotSelect)
	}
	if now, err := c.Selected(ctx, "ROUTER"); err != nil || now != "src/node one" {
		t.Errorf("Selected: %q %v", now, err)
	}
	if err := c.Reload(ctx, "/data/config.yaml"); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	if gotReloadPath != "/data/config.yaml" || gotForce != "true" {
		t.Errorf("reload request wrong: path=%q force=%q", gotReloadPath, gotForce)
	}
}
