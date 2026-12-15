package router

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/mrichlaz/proxy-router/internal/mihomo"
	"github.com/mrichlaz/proxy-router/internal/nodes"
)

func readFile(path string) ([]byte, error) { return os.ReadFile(path) }

func testWithMihomo(t *testing.T, bin, configPath string) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	return mihomo.TestConfig(ctx, bin, t.TempDir(), configPath)
}

// ---- fakes ----------------------------------------------------------------

type fakeController struct {
	mu          sync.Mutex
	delays      map[string]int // node id -> ms; absent means dead
	selected    string
	selectCalls []string
	reloads     int
	srv         *httptest.Server
}

func newFakeController(t *testing.T, delays map[string]int) *fakeController {
	fc := &fakeController{delays: delays}
	fc.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.EscapedPath()
		switch {
		case r.Method == http.MethodGet && p == "/version":
			fmt.Fprint(w, `{"version":"v-test"}`)
		case r.Method == http.MethodGet && strings.HasPrefix(p, "/proxies/") && strings.HasSuffix(p, "/delay"):
			raw := strings.TrimSuffix(strings.TrimPrefix(p, "/proxies/"), "/delay")
			name, _ := url.PathUnescape(raw)
			fc.mu.Lock()
			d, ok := fc.delays[name]
			fc.mu.Unlock()
			if !ok || d <= 0 {
				w.WriteHeader(http.StatusGatewayTimeout)
				fmt.Fprint(w, `{"message":"An error occurred in the delay test"}`)
				return
			}
			fmt.Fprintf(w, `{"delay":%d}`, d)
		case r.Method == http.MethodPut && strings.HasPrefix(p, "/proxies/"):
			raw := strings.TrimPrefix(p, "/proxies/")
			group, _ := url.PathUnescape(raw)
			var body struct {
				Name string `json:"name"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			fc.mu.Lock()
			fc.selected = body.Name
			fc.selectCalls = append(fc.selectCalls, group+":"+body.Name)
			fc.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPut && p == "/configs":
			fc.mu.Lock()
			fc.reloads++
			fc.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(fc.srv.Close)
	return fc
}

func (fc *fakeController) sel() string {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	return fc.selected
}

func (fc *fakeController) calls() []string {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	return append([]string(nil), fc.selectCalls...)
}

// fakeProxy is a stand-in for mihomo's mixed port. It answers 200 with the
// current exit IP unless the selected node is listed in dead.
type fakeProxy struct {
	mu   sync.Mutex
	ip   string
	ctrl *fakeController
	dead map[string]bool
	srv  *httptest.Server
}

func newFakeProxy(t *testing.T, ctrl *fakeController, ip string, dead ...string) *fakeProxy {
	fp := &fakeProxy{ip: ip, ctrl: ctrl, dead: map[string]bool{}}
	for _, d := range dead {
		fp.dead[d] = true
	}
	fp.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fp.mu.Lock()
		defer fp.mu.Unlock()
		if fp.dead[ctrl.sel()] {
			w.WriteHeader(http.StatusBadGateway)
			fmt.Fprint(w, "node unreachable")
			return
		}
		fmt.Fprint(w, fp.ip)
	}))
	t.Cleanup(fp.srv.Close)
	return fp
}

func (fp *fakeProxy) setIP(ip string) {
	fp.mu.Lock()
	fp.ip = ip
	fp.mu.Unlock()
}

func (fp *fakeProxy) setDead(ids ...string) {
	fp.mu.Lock()
	fp.dead = map[string]bool{}
	for _, id := range ids {
		fp.dead[id] = true
	}
	fp.mu.Unlock()
}

func portOf(rawURL string) int {
	u, _ := url.Parse(rawURL)
	p := 0
	fmt.Sscanf(u.Port(), "%d", &p)
	return p
}

func mkNode(src, name, country string) nodes.Node {
	return nodes.Node{
		ID: src + "/" + name, OrigName: name, Type: "vless", Server: "10.0.0.1", Port: 443,
		Source: src, Country: country, Key: src + "|" + name,
		Raw: map[string]any{"name": name, "type": "vless", "server": "10.0.0.1", "port": 443, "uuid": "u-" + name},
	}
}

func newTestRouter(t *testing.T, ctrl *fakeController, proxy *fakeProxy, list []nodes.Node) *Router {
	t.Helper()
	cfg := Config{
		ControlAddr: "127.0.0.1:0", MixedPort: portOf(proxy.srv.URL),
		ControllerAddr:  strings.TrimPrefix(ctrl.srv.URL, "http://"),
		RefreshInterval: time.Hour, ProbeInterval: time.Hour, ProbeTimeout: 2 * time.Second,
		NodeTimeout: time.Second, FetchTimeout: 5 * time.Second,
		ProbeURL: "http://probe.test/ip", DelayURL: "http://probe.test/ip",
		FailThreshold: 2, MaxNodes: 0, RotateBatch: 2, RotateConcurrency: 4, RotateBatches: 4,
		DataDir: t.TempDir(), MihomoBin: "mihomo", Secret: "test-secret", GroupName: "ROUTER",
	}
	r, err := New(cfg, func(f string, a ...any) { t.Logf(f, a...) })
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	r.setNodes(list)
	return r
}

// ---- tests ----------------------------------------------------------------

func TestRotatePicksLowestLatencyAndChangesExitIP(t *testing.T) {
	list := []nodes.Node{mkNode("s", "n0", "US"), mkNode("s", "n1", "US"), mkNode("s", "n2", "US"), mkNode("s", "n3", "US")}
	ctrl := newFakeController(t, map[string]int{"s/n1": 120, "s/n2": 40})
	proxy := newFakeProxy(t, ctrl, "2.2.2.2")
	r := newTestRouter(t, ctrl, proxy, list)
	r.current = "s/n0"
	r.exitIP = "1.1.1.1"

	res, err := r.Rotate(context.Background(), "")
	if err != nil {
		t.Fatalf("Rotate: %v", err)
	}
	if res.Node != "s/n2" {
		t.Errorf("picked %s, want lowest-latency s/n2", res.Node)
	}
	if res.ExitIP != "2.2.2.2" || !res.Changed || res.PreviousExitIP != "1.1.1.1" || res.PreviousNode != "s/n0" {
		t.Errorf("unexpected result: %+v", res)
	}
	if ctrl.sel() != "s/n2" {
		t.Errorf("controller selection = %q, want s/n2", ctrl.sel())
	}
	st := r.Status()
	if st.CurrentNode != "s/n2" || st.ExitIP != "2.2.2.2" {
		t.Errorf("status not updated: %+v", st)
	}
	if st.HealthyCount != 2 || st.DeadCount != 0 {
		t.Errorf("health counts: healthy=%d dead=%d, want 2/0 (only the first batch was probed)", st.HealthyCount, st.DeadCount)
	}
}

func TestRotateCountryFilter(t *testing.T) {
	list := []nodes.Node{mkNode("s", "jp-1", "JP"), mkNode("s", "us-1", "US"), mkNode("s", "jp-2", "JP")}
	ctrl := newFakeController(t, map[string]int{"s/jp-1": 90, "s/us-1": 10, "s/jp-2": 30})
	proxy := newFakeProxy(t, ctrl, "9.9.9.9")
	r := newTestRouter(t, ctrl, proxy, list)
	r.current = "s/us-1"

	res, err := r.Rotate(context.Background(), "jp")
	if err != nil {
		t.Fatalf("Rotate(jp): %v", err)
	}
	if res.Node != "s/jp-2" || res.CountryFilter != "JP" {
		t.Errorf("country filter ignored: %+v", res)
	}
	if res.CandidateDelay != 30 {
		t.Errorf("candidate delay = %d, want 30", res.CandidateDelay)
	}

	_, err = r.Rotate(context.Background(), "ZZ")
	var he *httpError
	if !errors.As(err, &he) || he.Code != http.StatusNotFound {
		t.Fatalf("want 404 httpError for unknown country, got %v", err)
	}
}

func TestRotateSameExitIPRetriesAnotherNode(t *testing.T) {
	list := []nodes.Node{mkNode("s", "n0", ""), mkNode("s", "n1", ""), mkNode("s", "n2", "")}
	ctrl := newFakeController(t, map[string]int{"s/n1": 10, "s/n2": 20})
	proxy := newFakeProxy(t, ctrl, "1.1.1.1") // same as current exit IP
	r := newTestRouter(t, ctrl, proxy, list)
	r.current = "s/n0"
	r.exitIP = "1.1.1.1"

	res, err := r.Rotate(context.Background(), "")
	if err != nil {
		t.Fatalf("Rotate: %v", err)
	}
	if res.Changed {
		t.Errorf("changed should be false when exit IP is identical: %+v", res)
	}
	if len(ctrl.calls()) < 2 {
		t.Errorf("expected at least 2 selections to escape the same exit IP, got %v", ctrl.calls())
	}
}

func TestProbeFailureTriggersFailover(t *testing.T) {
	list := []nodes.Node{mkNode("s", "dead", ""), mkNode("s", "good1", ""), mkNode("s", "good2", "")}
	ctrl := newFakeController(t, map[string]int{"s/good1": 50, "s/good2": 80})
	proxy := newFakeProxy(t, ctrl, "3.3.3.3", "s/dead")
	r := newTestRouter(t, ctrl, proxy, list)
	r.current = "s/dead"
	ctrl.mu.Lock()
	ctrl.selected = "s/dead"
	ctrl.mu.Unlock()

	r.probeOnce(context.Background())
	if r.Status().CurrentNode != "s/dead" {
		t.Fatalf("switched after 1 failure; threshold is 2")
	}
	if r.Status().ConsecutiveFailures != 1 {
		t.Errorf("consecutive failures = %d, want 1", r.Status().ConsecutiveFailures)
	}
	r.probeOnce(context.Background())
	st := r.Status()
	if st.CurrentNode != "s/good1" {
		t.Fatalf("after 2 failures current = %q, want s/good1 (lowest latency healthy)", st.CurrentNode)
	}
	if st.ExitIP != "3.3.3.3" || st.ConsecutiveFailures != 0 {
		t.Errorf("post-failover state wrong: %+v", st)
	}
	if ctrl.sel() != "s/good1" {
		t.Errorf("controller selection = %q", ctrl.sel())
	}
}

func TestProbeSuccessUpdatesState(t *testing.T) {
	list := []nodes.Node{mkNode("s", "n0", "")}
	ctrl := newFakeController(t, nil)
	proxy := newFakeProxy(t, ctrl, "5.6.7.8")
	r := newTestRouter(t, ctrl, proxy, list)
	r.current = "s/n0"
	r.exitIP = "old"
	r.probeOnce(context.Background())
	st := r.Status()
	if st.ExitIP != "5.6.7.8" || st.ConsecutiveFailures != 0 || st.HealthyCount != 1 {
		t.Errorf("unexpected status: %+v", st)
	}
	if st.LastProbe == nil {
		t.Error("last_probe not set")
	}
}

func TestRefreshStaleWhileErrorKeepsNodes(t *testing.T) {
	good := "proxies:\n" +
		"  - {name: a, type: trojan, server: 1.1.1.1, port: 443, password: p}\n" +
		"  - {name: b, type: trojan, server: 2.2.2.2, port: 443, password: p}\n"
	var mu sync.Mutex
	status := http.StatusOK
	body := good
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if status != http.StatusOK {
			w.WriteHeader(status)
			return
		}
		fmt.Fprint(w, body)
	}))
	defer srv.Close()

	ctrl := newFakeController(t, nil)
	proxy := newFakeProxy(t, ctrl, "1.1.1.1")
	r := newTestRouter(t, ctrl, proxy, nil)
	r.srcs = []*SourceState{{Name: "t", URLs: []string{srv.URL + "/clash.yaml"}}}

	changed, total := r.refreshOnce(context.Background())
	if !changed || total != 2 {
		t.Fatalf("initial refresh: changed=%v total=%d", changed, total)
	}
	mu.Lock()
	status = http.StatusNotFound
	mu.Unlock()
	changed, total = r.refreshOnce(context.Background())
	st := r.Status()
	if changed {
		t.Error("changed must be false on upstream failure")
	}
	if total != 2 || len(r.srcs[0].Nodes) != 2 {
		t.Errorf("previous node list not kept: total=%d nodes=%d", total, len(r.srcs[0].Nodes))
	}
	if !st.StaleAny || !st.Sources[0].Stale {
		t.Errorf("status should flag stale: %+v", st.Sources)
	}
	if st.Sources[0].LastError == "" || !strings.Contains(st.Sources[0].LastError, "404") {
		t.Errorf("last_error not recorded: %q", st.Sources[0].LastError)
	}
	if st.Sources[0].NodeCount != 2 {
		t.Errorf("node_count = %d, want 2", st.Sources[0].NodeCount)
	}
	// recovery: 200 again clears stale
	mu.Lock()
	status = http.StatusOK
	body = good + "  - {name: c, type: trojan, server: 3.3.3.3, port: 443, password: p}\n"
	mu.Unlock()
	changed, total = r.refreshOnce(context.Background())
	if !changed || total != 3 {
		t.Errorf("recovery: changed=%v total=%d", changed, total)
	}
	if r.Status().StaleAny {
		t.Error("stale not cleared after successful refresh")
	}
}

func TestRefreshNodeCountCollapseKeepsPrevious(t *testing.T) {
	var mu sync.Mutex
	var body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		fmt.Fprint(w, body)
	}))
	defer srv.Close()
	var sb strings.Builder
	sb.WriteString("proxies:\n")
	for i := 0; i < 50; i++ {
		fmt.Fprintf(&sb, "  - {name: n%d, type: trojan, server: 10.0.0.%d, port: 443, password: p%d}\n", i, i+1, i)
	}
	mu.Lock()
	body = sb.String()
	mu.Unlock()

	ctrl := newFakeController(t, nil)
	proxy := newFakeProxy(t, ctrl, "1.1.1.1")
	r := newTestRouter(t, ctrl, proxy, nil)
	r.srcs = []*SourceState{{Name: "t", URLs: []string{srv.URL + "/x"}}}
	if _, total := r.refreshOnce(context.Background()); total != 50 {
		t.Fatalf("initial total = %d", total)
	}
	// upstream returns only 5 nodes (< 20% of 50): keep the 50
	mu.Lock()
	body = "proxies:\n" +
		"  - {name: a, type: trojan, server: 1.1.1.1, port: 443, password: p}\n" +
		"  - {name: b, type: trojan, server: 2.2.2.2, port: 443, password: p}\n"
	mu.Unlock()
	changed, total := r.refreshOnce(context.Background())
	if changed || total != 50 {
		t.Errorf("collapse should keep previous: changed=%v total=%d", changed, total)
	}
	if !r.srcs[0].Stale || !strings.Contains(r.srcs[0].LastError, "collapsed") {
		t.Errorf("expected collapse error, got stale=%v err=%q", r.srcs[0].Stale, r.srcs[0].LastError)
	}
	// unparsable body: also stale, still kept
	mu.Lock()
	body = "proxies: [this is not valid"
	mu.Unlock()
	changed, total = r.refreshOnce(context.Background())
	if changed || total != 50 || !r.srcs[0].Stale {
		t.Errorf("parse failure should keep previous: changed=%v total=%d stale=%v", changed, total, r.srcs[0].Stale)
	}
}

func TestApplyNodesWritesConfig(t *testing.T) {
	ctrl := newFakeController(t, nil)
	proxy := newFakeProxy(t, ctrl, "1.1.1.1")
	r := newTestRouter(t, ctrl, proxy, nil)
	r.cfg.MaxNodes = 10
	r.cfg.MixedPort = 7890
	r.cfg.ControllerAddr = "127.0.0.1:9090"
	r.srcs = []*SourceState{
		{Name: "a", Nodes: []nodes.Node{mkNode("a", "one", "JP"), mkNode("a", "two", "US")}},
		{Name: "b", Nodes: []nodes.Node{mkNode("b", "three", "DE")}},
	}
	if err := r.applyNodes(context.Background(), true); err != nil {
		t.Fatalf("applyNodes: %v", err)
	}
	raw, err := readFile(r.cfg.configPath())
	if err != nil {
		t.Fatalf("config not written: %v", err)
	}
	var doc configDoc
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("config is not valid yaml: %v", err)
	}
	if doc.MixedPort != 7890 || !doc.AllowLan || doc.Mode != "rule" || doc.Secret != "test-secret" {
		t.Errorf("config header wrong: %+v", doc)
	}
	if doc.ExternalController != r.cfg.ControllerAddr || !strings.HasPrefix(doc.ExternalController, "127.0.0.1:") {
		t.Errorf("controller must bind loopback: %q", doc.ExternalController)
	}
	if len(doc.Proxies) != 3 {
		t.Errorf("want 3 proxies, got %d", len(doc.Proxies))
	}
	if len(doc.ProxyGroups) != 1 || doc.ProxyGroups[0].Name != "ROUTER" || doc.ProxyGroups[0].Type != "select" {
		t.Fatalf("proxy group wrong: %+v", doc.ProxyGroups)
	}
	if len(doc.ProxyGroups[0].Proxies) != 3 {
		t.Errorf("selector should list all nodes: %v", doc.ProxyGroups[0].Proxies)
	}
	if len(doc.Rules) != 1 || doc.Rules[0] != "MATCH,ROUTER" {
		t.Errorf("rules wrong: %v", doc.Rules)
	}
	if r.Status().TotalNodes != 3 {
		t.Errorf("total nodes = %d", r.Status().TotalNodes)
	}
	// the rendered config must be accepted by a real mihomo when one is on PATH
	if bin, err := exec.LookPath("mihomo"); err == nil {
		if err := testWithMihomo(t, bin, r.cfg.configPath()); err != nil {
			t.Errorf("mihomo rejected generated config: %v", err)
		}
	}
}

func TestApplyNodesSkipsWorkWhenUnchangedAndNotLive(t *testing.T) {
	ctrl := newFakeController(t, nil)
	proxy := newFakeProxy(t, ctrl, "1.1.1.1")
	r := newTestRouter(t, ctrl, proxy, nil)
	r.srcs = []*SourceState{{Name: "a", Nodes: []nodes.Node{mkNode("a", "one", "")}}}
	if err := r.applyNodes(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	// second call with changed=false on a non-live router is a no-op
	if err := r.applyNodes(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if ctrl.reloads != 0 {
		t.Errorf("no reload expected when mihomo is not running, got %d", ctrl.reloads)
	}
}

func TestStatusShape(t *testing.T) {
	ctrl := newFakeController(t, map[string]int{"s/n0": 10})
	proxy := newFakeProxy(t, ctrl, "4.4.4.4")
	r := newTestRouter(t, ctrl, proxy, []nodes.Node{mkNode("s", "n0", "JP")})
	r.current = "s/n0"
	r.exitIP = "4.4.4.4"
	r.latencyMs = 123
	r.srcs = []*SourceState{{Name: "freeharbor", URLs: []string{"https://a", "https://b"}, Nodes: []nodes.Node{mkNode("s", "n0", "JP")}, LastOK: time.Now().Add(-90 * time.Second), URLUsed: "https://a", Stale: true, LastError: "boom"}}
	b, _ := json.Marshal(r.Status())
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"current_node", "exit_ip", "healthy_count", "total_nodes", "last_refresh", "mihomo_pid", "stale_any", "sources", "latency_ms", "consecutive_failures"} {
		if _, ok := m[k]; !ok {
			t.Errorf("status missing key %q", k)
		}
	}
	src := m["sources"].([]any)[0].(map[string]any)
	for _, k := range []string{"name", "last_ok", "age_s", "node_count", "stale", "url_used", "last_error"} {
		if _, ok := src[k]; !ok {
			t.Errorf("source status missing key %q", k)
		}
	}
	if src["age_s"].(float64) < 89 || src["stale"].(bool) != true {
		t.Errorf("source status values wrong: %v", src)
	}
	if m["current_country"] != "JP" || m["current_type"] != "vless" {
		t.Errorf("current node metadata missing: %v", m)
	}
}

func TestLoadConfigDefaultsAndOverrides(t *testing.T) {
	env := map[string]string{}
	get := func(k string) string { return env[k] }
	cfg, err := LoadConfig(get)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.MixedPort != 7890 || cfg.ControlAddr != ":7891" || cfg.ControllerAddr != "127.0.0.1:9090" {
		t.Errorf("default ports wrong: %+v", cfg)
	}
	if cfg.RefreshInterval != 3*time.Hour || cfg.ProbeInterval != 60*time.Second || cfg.FailThreshold != 2 || cfg.MaxNodes != 2000 {
		t.Errorf("default tunables wrong: %+v", cfg)
	}
	if cfg.ProbeURL != "https://api.ipify.org" || cfg.DelayURL != "http://www.gstatic.com/generate_204" {
		t.Errorf("default probe urls wrong: %q %q", cfg.ProbeURL, cfg.DelayURL)
	}
	env["SOURCES"] = "x=https://e/x"
	env["REFRESH_INTERVAL"] = "1800" // bare seconds
	env["PROBE_INTERVAL"] = "45s"
	env["CONTROL_PORT"] = "9001"
	env["MAX_NODES"] = "500"
	env["FAIL_THRESHOLD"] = "3"
	env["MIXED_PORT"] = "17890"
	env["MIHOMO_SECRET"] = "abc"
	cfg, err = LoadConfig(get)
	if err != nil {
		t.Fatalf("LoadConfig overrides: %v", err)
	}
	if cfg.RefreshInterval != 30*time.Minute || cfg.ProbeInterval != 45*time.Second {
		t.Errorf("durations not parsed: %v %v", cfg.RefreshInterval, cfg.ProbeInterval)
	}
	if cfg.ControlAddr != ":9001" || cfg.MaxNodes != 500 || cfg.FailThreshold != 3 || cfg.MixedPort != 17890 || cfg.Secret != "abc" {
		t.Errorf("overrides not applied: %+v", cfg)
	}
	env["REFRESH_INTERVAL"] = "nope"
	if _, err := LoadConfig(get); err == nil {
		t.Error("bad duration should fail")
	}
	env["REFRESH_INTERVAL"] = "3h"
	env["MAX_NODES"] = "-1"
	if _, err := LoadConfig(get); err == nil {
		t.Error("negative MAX_NODES should fail")
	}
}
