// Package router owns the node pool: fetching sources, building the mihomo
// config, hot reloading, probing the current node and rotating/failing over.
package router

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/mrichlaz/proxy-router/internal/mihomo"
	"github.com/mrichlaz/proxy-router/internal/nodes"
	"github.com/mrichlaz/proxy-router/internal/sources"
)

var randRead = rand.Read

// Health is what we know about one node from probes.
type Health struct {
	Status    string    `json:"status"` // healthy | dead
	LatencyMs int       `json:"latency_ms"`
	LastCheck time.Time `json:"last_check"`
}

// SourceState is the live state of one configured source.
type SourceState struct {
	Name        string
	URLs        []string
	Nodes       []nodes.Node
	ETag        string
	LastMod     string
	URLUsed     string
	LastOK      time.Time
	LastChanged time.Time
	LastError   string
	Stale       bool
}

// Router is the long-lived coordinator.
type Router struct {
	cfg      Config
	specs    []sources.Spec
	sup      *mihomo.Supervisor
	mc       *mihomo.Client
	fetcher  *sources.Fetcher
	logf     func(string, ...any)
	proxyURL *url.URL

	mu          sync.RWMutex
	srcs        []*SourceState
	nodes       []nodes.Node
	index       map[string]int
	health      map[string]*Health
	current     string
	exitIP      string
	latencyMs   int
	consecFails int
	lastProbe   time.Time
	lastRefresh time.Time
	lastError   string
	applied     bool
	rotating    bool
	startedAt   time.Time

	rotMu sync.Mutex
}

// New builds a Router from cfg.
func New(cfg Config, logf func(string, ...any)) (*Router, error) {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	srcSpec := cfg.Sources
	if strings.TrimSpace(srcSpec) == "" {
		srcSpec = sources.DefaultSources
	}
	specs, err := sources.ParseSpecs(srcSpec)
	if err != nil {
		return nil, err
	}
	if cfg.Secret == "" {
		cfg.Secret = randomSecret()
	}
	r := &Router{
		cfg:     cfg,
		specs:   specs,
		mc:      mihomo.NewClient(cfg.ControllerAddr, cfg.Secret),
		fetcher: sources.NewFetcher(cfg.FetchTimeout),
		logf:    logf,
		index:   map[string]int{},
		health:  map[string]*Health{},
	}
	u, _ := url.Parse("http://" + cfg.mixedAddr())
	r.proxyURL = u
	r.sup = &mihomo.Supervisor{
		Bin:        cfg.MihomoBin,
		DataDir:    cfg.DataDir,
		ConfigPath: cfg.configPath(),
		Logf:       logf,
	}
	for _, s := range specs {
		r.srcs = append(r.srcs, &SourceState{Name: s.Name, URLs: s.URLs})
	}
	return r, nil
}

// Run starts everything and blocks until ctx is cancelled.
func (r *Router) Run(ctx context.Context) error {
	r.startedAt = time.Now()
	for _, d := range []string{r.cfg.DataDir, r.cfg.validateDir()} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return fmt.Errorf("mkdir %s: %w", d, err)
		}
	}
	// 1. initial fetch: retry until at least one node exists.
	for {
		changed, total := r.refreshOnce(ctx)
		if total > 0 {
			if err := r.applyNodes(ctx, changed); err != nil {
				r.logf("initial config apply failed: %v", err)
			} else {
				break
			}
		}
		r.logf("initial fetch: no usable nodes yet; retrying in 10s")
		if !sleepCtx(ctx, 10*time.Second) {
			return ctx.Err()
		}
	}
	r.logf("initial fetch done: %d nodes from %d sources", r.nodeCount(), len(r.srcs))

	// 2. start mihomo and wait for the controller.
	go r.sup.Run(ctx)
	defer r.sup.Stop()
	if err := r.waitController(ctx, 30*time.Second); err != nil {
		return fmt.Errorf("mihomo controller not ready: %w", err)
	}
	r.logf("mihomo ready: %s (pid %d)", r.version(ctx), r.sup.PID())

	// 3. initial node selection.
	r.rotMu.Lock()
	if err := r.selectInitial(ctx); err != nil {
		r.logf("initial selection failed: %v", err)
	}
	r.rotMu.Unlock()

	// 4. background loops + control API.
	go r.refreshLoop(ctx)
	go r.probeLoop(ctx)
	return r.serveControl(ctx)
}

func (r *Router) version(ctx context.Context) string {
	v, err := r.mc.Version(ctx)
	if err != nil {
		return "?"
	}
	return v
}

func (r *Router) waitController(ctx context.Context, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		cctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		_, err := r.mc.Version(cctx)
		cancel()
		if err == nil {
			return nil
		}
		if !sleepCtx(ctx, 300*time.Millisecond) {
			return ctx.Err()
		}
	}
	return errors.New("timeout waiting for controller /version")
}

// ---------------------------------------------------------------- refreshing

func (r *Router) refreshLoop(ctx context.Context) {
	t := time.NewTicker(r.cfg.RefreshInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			changed, total := r.refreshOnce(ctx)
			if total == 0 {
				r.logf("refresh: still no nodes; keeping previous state")
				continue
			}
			if changed {
				if err := r.applyNodes(ctx, true); err != nil {
					r.setLastError(err.Error())
					r.logf("refresh: apply failed: %v", err)
				}
			} else {
				r.logf("refresh: no list change")
			}
		}
	}
}

type fetchOutcome struct {
	body        []byte
	urlUsed     string
	etag        string
	lastMod     string
	notModified bool
	err         error
	attempts    []string
}

// refreshOnce fetches every source once, updating state. Stale-while-error:
// on any failure the previous node list is kept and the source is marked stale.
func (r *Router) refreshOnce(ctx context.Context) (changed bool, total int) {
	outcomes := make([]fetchOutcome, len(r.srcs))
	var wg sync.WaitGroup
	for i := range r.srcs {
		st := r.srcs[i]
		wg.Add(1)
		go func(i int, st *SourceState) {
			defer wg.Done()
			res := r.fetcher.Fetch(ctx, st.URLs, st.URLUsed, st.ETag, st.LastMod)
			outcomes[i] = fetchOutcome{
				body: res.Body, urlUsed: res.URLUsed, etag: res.ETag, lastMod: res.LastMod,
				notModified: res.NotModified, err: res.Err, attempts: res.Attempts,
			}
		}(i, st)
	}
	wg.Wait()

	now := time.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, st := range r.srcs {
		o := outcomes[i]
		if o.err != nil {
			st.Stale = true
			st.LastError = o.err.Error()
			r.logf("source %s: fetch failed (%v); keeping %d nodes (stale)", st.Name, o.err, len(st.Nodes))
			continue
		}
		if o.notModified {
			st.LastOK = now
			st.Stale = false
			st.LastError = ""
			r.logf("source %s: not modified (304 via %s), %d nodes", st.Name, o.urlUsed, len(st.Nodes))
			continue
		}
		list, perr := nodes.Parse(o.body, st.Name)
		if perr != nil {
			st.Stale = true
			st.LastError = "parse: " + perr.Error()
			r.logf("source %s: parse failed (%v); keeping %d nodes (stale)", st.Name, perr, len(st.Nodes))
			continue
		}
		if len(st.Nodes) > 0 && float64(len(list)) < 0.2*float64(len(st.Nodes)) {
			st.Stale = true
			st.LastError = fmt.Sprintf("node count collapsed %d -> %d; kept previous list", len(st.Nodes), len(list))
			r.logf("source %s: %s", st.Name, st.LastError)
			continue
		}
		changedList := !sameIDs(st.Nodes, list)
		if changedList {
			st.Nodes = list
			st.LastChanged = now
			changed = true
		}
		st.ETag, st.LastMod, st.URLUsed = o.etag, o.lastMod, o.urlUsed
		st.LastOK = now
		st.Stale = false
		st.LastError = ""
		if changedList {
			r.logf("source %s: ok via %s: %d nodes (list changed)", st.Name, o.urlUsed, len(list))
		} else {
			r.logf("source %s: ok via %s: %d nodes (unchanged)", st.Name, o.urlUsed, len(list))
		}
	}
	total = 0
	for _, st := range r.srcs {
		total += len(st.Nodes)
	}
	return changed, total
}

// applyNodes merges all source lists, writes and validates the mihomo config,
// hot reloads mihomo (if running) and re-applies the selection.
func (r *Router) applyNodes(ctx context.Context, changed bool) error {
	r.mu.RLock()
	lists := make([]nodes.SourceNodes, 0, len(r.srcs))
	for _, st := range r.srcs {
		lists = append(lists, nodes.SourceNodes{Name: st.Name, Nodes: st.Nodes})
	}
	live := r.sup != nil && r.sup.PID() != 0
	r.mu.RUnlock()

	merged := nodes.Merge(lists, r.cfg.MaxNodes)
	if len(merged) == 0 {
		return errors.New("no nodes to apply")
	}
	if live && !changed && r.applied {
		return nil
	}
	cfgPath := r.cfg.configPath()
	if !live {
		if err := r.writeConfigFile(cfgPath, merged); err != nil {
			return err
		}
		r.setNodes(merged)
		r.mu.Lock()
		r.applied = true
		r.lastRefresh = time.Now()
		r.mu.Unlock()
		r.logf("config written: %d nodes (max %d) -> %s", len(merged), r.cfg.MaxNodes, cfgPath)
		return nil
	}
	// Validate a candidate file before touching the live config.
	tmp := filepath.Join(r.cfg.DataDir, "config.candidate.yaml")
	if err := r.writeConfigFile(tmp, merged); err != nil {
		return err
	}
	if err := mihomo.TestConfig(ctx, r.cfg.MihomoBin, r.cfg.validateDir(), tmp); err != nil {
		r.logf("config validation failed (%v); pruning invalid nodes", err)
		pruned, perr := r.prune(ctx, merged, tmp)
		if perr != nil {
			return fmt.Errorf("config validation failed: %v; prune: %v", err, perr)
		}
		merged = pruned
		if err := r.writeConfigFile(tmp, merged); err != nil {
			return err
		}
		if err := mihomo.TestConfig(ctx, r.cfg.MihomoBin, r.cfg.validateDir(), tmp); err != nil {
			return fmt.Errorf("config still invalid after pruning: %v", err)
		}
	}
	if err := os.Rename(tmp, cfgPath); err != nil {
		return fmt.Errorf("install config: %w", err)
	}
	r.setNodes(merged)
	if err := r.mc.Reload(ctx, cfgPath); err != nil {
		return fmt.Errorf("hot reload: %w", err)
	}
	r.mu.Lock()
	r.lastRefresh = time.Now()
	r.lastError = ""
	r.applied = true
	cur := r.current
	r.mu.Unlock()
	r.logf("hot reload ok: %d nodes (max %d), mihomo pid %d unchanged", len(merged), r.cfg.MaxNodes, r.sup.PID())

	// Reload resets the selector to its first proxy; restore the selection if
	// the node survived.
	if cur != "" {
		if _, ok := r.lookup(cur); ok {
			if err := r.mc.Select(ctx, r.cfg.GroupName, cur); err != nil {
				r.logf("restore selection %s: %v", cur, err)
			} else {
				r.logf("selection kept: %s", cur)
			}
		} else {
			r.mu.Lock()
			r.current = ""
			r.exitIP = ""
			r.mu.Unlock()
			r.rotMu.Lock()
			if err := r.selectInitial(ctx); err != nil {
				r.logf("reselect after reload: %v", err)
			}
			r.rotMu.Unlock()
		}
	}
	return nil
}

func (r *Router) setNodes(list []nodes.Node) {
	idx := make(map[string]int, len(list))
	for i, n := range list {
		idx[n.ID] = i
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.nodes = list
	r.index = idx
	// drop health for nodes that no longer exist
	for id := range r.health {
		if _, ok := idx[id]; !ok {
			delete(r.health, id)
		}
	}
}

func (r *Router) lookup(id string) (nodes.Node, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	i, ok := r.index[id]
	if !ok {
		return nodes.Node{}, false
	}
	return r.nodes[i], true
}

func (r *Router) nodeCount() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.nodes)
}

func (r *Router) setLastError(msg string) {
	r.mu.Lock()
	r.lastError = msg
	r.mu.Unlock()
}

// prune removes nodes that make mihomo reject the config, one at a time, by
// bisecting the list until the offending entry is isolated.
func (r *Router) prune(ctx context.Context, list []nodes.Node, tmpPath string) ([]nodes.Node, error) {
	for attempt := 0; attempt < 8; attempt++ {
		bad, ok := r.findBad(ctx, list, tmpPath)
		if !ok {
			return nil, errors.New("cannot isolate a single failing node (both halves valid alone)")
		}
		r.logf("dropping invalid node %s (%s)", bad.ID, bad.Type)
		out := make([]nodes.Node, 0, len(list)-1)
		for _, n := range list {
			if n.ID != bad.ID {
				out = append(out, n)
			}
		}
		list = out
		if err := r.writeConfigFile(tmpPath, list); err != nil {
			return nil, err
		}
		if err := mihomo.TestConfig(ctx, r.cfg.MihomoBin, r.cfg.validateDir(), tmpPath); err == nil {
			return list, nil
		}
	}
	return nil, errors.New("more than 8 invalid nodes")
}

func (r *Router) findBad(ctx context.Context, list []nodes.Node, tmpPath string) (nodes.Node, bool) {
	if len(list) == 1 {
		return list[0], true
	}
	mid := len(list) / 2
	first, second := list[:mid], list[mid:]
	if err := r.writeConfigFile(tmpPath, first); err != nil {
		return nodes.Node{}, false
	}
	if err := mihomo.TestConfig(ctx, r.cfg.MihomoBin, r.cfg.validateDir(), tmpPath); err != nil {
		return r.findBad(ctx, first, tmpPath)
	}
	if err := r.writeConfigFile(tmpPath, second); err != nil {
		return nodes.Node{}, false
	}
	if err := mihomo.TestConfig(ctx, r.cfg.MihomoBin, r.cfg.validateDir(), tmpPath); err != nil {
		return r.findBad(ctx, second, tmpPath)
	}
	return nodes.Node{}, false
}

type groupDoc struct {
	Name    string   `yaml:"name"`
	Type    string   `yaml:"type"`
	Proxies []string `yaml:"proxies"`
}

type configDoc struct {
	MixedPort          int              `yaml:"mixed-port"`
	AllowLan           bool             `yaml:"allow-lan"`
	BindAddress        string           `yaml:"bind-address"`
	Mode               string           `yaml:"mode"`
	LogLevel           string           `yaml:"log-level"`
	IPv6               bool             `yaml:"ipv6"`
	UnifiedDelay       bool             `yaml:"unified-delay"`
	ExternalController string           `yaml:"external-controller"`
	Secret             string           `yaml:"secret"`
	Proxies            []map[string]any `yaml:"proxies"`
	ProxyGroups        []groupDoc       `yaml:"proxy-groups"`
	Rules              []string         `yaml:"rules"`
}

func (r *Router) renderConfig(list []nodes.Node) ([]byte, error) {
	proxies := make([]map[string]any, 0, len(list))
	ids := make([]string, 0, len(list))
	for _, n := range list {
		proxies = append(proxies, n.Config())
		ids = append(ids, n.ID)
	}
	doc := configDoc{
		MixedPort:          r.cfg.MixedPort,
		AllowLan:           true,
		BindAddress:        "*",
		Mode:               "rule",
		LogLevel:           "warning",
		IPv6:               false,
		UnifiedDelay:       true,
		ExternalController: r.cfg.ControllerAddr,
		Secret:             r.cfg.Secret,
		Proxies:            proxies,
		ProxyGroups:        []groupDoc{{Name: r.cfg.GroupName, Type: "select", Proxies: ids}},
		Rules:              []string{"MATCH," + r.cfg.GroupName},
	}
	return yaml.Marshal(&doc)
}

func (r *Router) writeConfigFile(path string, list []nodes.Node) error {
	b, err := r.renderConfig(list)
	if err != nil {
		return fmt.Errorf("render config: %w", err)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return fmt.Errorf("write %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("rename %s: %w", path, err)
	}
	return nil
}

// ------------------------------------------------------------------ probing

func (r *Router) probeLoop(ctx context.Context) {
	t := time.NewTicker(r.cfg.ProbeInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			r.probeOnce(ctx)
		}
	}
}

// probeThroughProxy performs one request through the local mixed port and
// returns the exit IP reported by PROBE_URL (when the body is an IP).
func (r *Router) probeThroughProxy(ctx context.Context) (string, time.Duration, error) {
	tr := &http.Transport{
		Proxy:               http.ProxyURL(r.proxyURL),
		DisableKeepAlives:   true,
		TLSHandshakeTimeout: 5 * time.Second,
		DialContext:         (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
	}
	defer tr.CloseIdleConnections()
	c := &http.Client{Transport: tr, Timeout: r.cfg.ProbeTimeout}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.cfg.ProbeURL, nil)
	if err != nil {
		return "", 0, err
	}
	start := time.Now()
	resp, err := c.Do(req)
	lat := time.Since(start)
	if err != nil {
		return "", lat, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 128))
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
		return "", lat, fmt.Errorf("probe HTTP %d", resp.StatusCode)
	}
	ip := strings.TrimSpace(string(body))
	if net.ParseIP(ip) == nil {
		ip = ""
	}
	return ip, lat, nil
}

// probeOnce is one supervision tick: probe the current node, and fail over
// after FailThreshold consecutive failures.
func (r *Router) probeOnce(ctx context.Context) {
	r.mu.RLock()
	cur := r.current
	r.mu.RUnlock()
	if cur == "" {
		r.rotMu.Lock()
		if err := r.selectInitial(ctx); err != nil {
			r.logf("probe: no current node and selection failed: %v", err)
		}
		r.rotMu.Unlock()
		return
	}
	ip, lat, err := r.probeThroughProxy(ctx)
	if err == nil {
		r.mu.Lock()
		if ip != "" {
			r.exitIP = ip
		}
		r.latencyMs = int(lat.Milliseconds())
		r.consecFails = 0
		r.lastProbe = time.Now()
		r.health[cur] = &Health{Status: "healthy", LatencyMs: int(lat.Milliseconds()), LastCheck: time.Now()}
		r.mu.Unlock()
		return
	}
	r.mu.Lock()
	r.consecFails++
	fails := r.consecFails
	r.lastProbe = time.Now()
	h := r.health[cur]
	if h == nil {
		h = &Health{}
		r.health[cur] = h
	}
	h.Status = "dead"
	h.LastCheck = time.Now()
	r.mu.Unlock()
	r.logf("probe failed for %s: %v (consecutive %d/%d)", cur, err, fails, r.cfg.FailThreshold)
	if fails >= r.cfg.FailThreshold {
		r.rotMu.Lock()
		defer r.rotMu.Unlock()
		r.mu.RLock()
		still := r.current
		r.mu.RUnlock()
		if still != cur {
			return // someone else already switched
		}
		r.logf("failover: %s failed %d times; switching", cur, fails)
		r.failover(ctx, cur)
	}
}

// selectInitial picks the first healthy node (lowest latency in the first batch).
func (r *Router) selectInitial(ctx context.Context) error {
	nd, delay, ok := r.pickHealthy(ctx, "", "")
	if !ok {
		return errors.New("no healthy node found")
	}
	ip, lat, err := r.selectNode(ctx, nd)
	if err != nil {
		return err
	}
	r.logf("initial selection: %s (%s %s:%d) delay=%dms exit_ip=%s", nd.ID, nd.Type, nd.Server, nd.Port, delay, ip)
	_ = lat
	return nil
}

// failover switches away from a failing node to the best healthy candidate.
func (r *Router) failover(ctx context.Context, failed string) {
	exclude := failed
	for attempt := 0; attempt < 3; attempt++ {
		nd, delay, ok := r.pickHealthy(ctx, exclude, "")
		if !ok {
			r.logf("failover: no healthy candidate found")
			return
		}
		ip, lat, err := r.selectNode(ctx, nd)
		if err != nil {
			r.logf("failover: candidate %s failed verification: %v", nd.ID, err)
			exclude = nd.ID
			continue
		}
		r.logf("failover: switched %s -> %s (%s %s:%d) delay=%dms exit_ip=%s latency=%dms", failed, nd.ID, nd.Type, nd.Server, nd.Port, delay, ip, lat)
		return
	}
	r.logf("failover: gave up after 3 candidates")
}

// pickHealthy probes candidates in batches via the mihomo delay API and returns
// the lowest-latency healthy node different from exclude. Candidates are
// scanned starting just after exclude so rotation moves through the list.
func (r *Router) pickHealthy(ctx context.Context, exclude, country string) (nodes.Node, int, bool) {
	r.mu.RLock()
	list := r.nodes
	start := 0
	if i, ok := r.index[exclude]; ok {
		start = i + 1
	}
	r.mu.RUnlock()
	if len(list) == 0 {
		return nodes.Node{}, 0, false
	}
	cands := make([]nodes.Node, 0, len(list))
	for k := 0; k < len(list); k++ {
		nd := list[(start+k)%len(list)]
		if nd.ID == exclude {
			continue
		}
		if country != "" && !MatchCountry(nd, country) {
			continue
		}
		cands = append(cands, nd)
	}
	if len(cands) == 0 {
		return nodes.Node{}, 0, false
	}
	timeoutMs := int(r.cfg.NodeTimeout / time.Millisecond)
	for b := 0; b < r.cfg.RotateBatches && b*r.cfg.RotateBatch < len(cands); b++ {
		lo := b * r.cfg.RotateBatch
		hi := lo + r.cfg.RotateBatch
		if hi > len(cands) {
			hi = len(cands)
		}
		batch := cands[lo:hi]
		type res struct {
			nd    nodes.Node
			delay int
			err   error
		}
		out := make(chan res, len(batch))
		sem := make(chan struct{}, r.cfg.RotateConcurrency)
		var wg sync.WaitGroup
		for _, nd := range batch {
			wg.Add(1)
			go func(nd nodes.Node) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				cctx, cancel := context.WithTimeout(ctx, r.cfg.NodeTimeout+2*time.Second)
				defer cancel()
				d, err := r.mc.Delay(cctx, nd.ID, r.cfg.DelayURL, timeoutMs)
				out <- res{nd, d, err}
			}(nd)
		}
		wg.Wait()
		close(out)
		best := nodes.Node{}
		bestDelay := 0
		found := false
		now := time.Now()
		for x := range out {
			if x.err != nil {
				r.mu.Lock()
				r.health[x.nd.ID] = &Health{Status: "dead", LastCheck: now}
				r.mu.Unlock()
				continue
			}
			r.mu.Lock()
			r.health[x.nd.ID] = &Health{Status: "healthy", LatencyMs: x.delay, LastCheck: now}
			r.mu.Unlock()
			if !found || x.delay < bestDelay {
				best, bestDelay, found = x.nd, x.delay, true
			}
		}
		if found {
			return best, bestDelay, true
		}
	}
	return nodes.Node{}, 0, false
}

// selectNode switches the selector group to nd and verifies it end to end.
func (r *Router) selectNode(ctx context.Context, nd nodes.Node) (string, int, error) {
	if err := r.mc.Select(ctx, r.cfg.GroupName, nd.ID); err != nil {
		return "", 0, err
	}
	ip, lat, err := r.probeThroughProxy(ctx)
	if err != nil {
		r.mu.Lock()
		r.health[nd.ID] = &Health{Status: "dead", LastCheck: time.Now()}
		r.mu.Unlock()
		return "", 0, fmt.Errorf("verify %s: %w", nd.ID, err)
	}
	ms := int(lat.Milliseconds())
	r.mu.Lock()
	r.current = nd.ID
	if ip != "" {
		r.exitIP = ip
	}
	r.latencyMs = ms
	r.consecFails = 0
	r.lastProbe = time.Now()
	r.health[nd.ID] = &Health{Status: "healthy", LatencyMs: ms, LastCheck: time.Now()}
	r.mu.Unlock()
	return ip, ms, nil
}

// RotateResult is the response of POST /rotate.
type RotateResult struct {
	Node           string `json:"node"`
	Type           string `json:"type"`
	Server         string `json:"server"`
	Country        string `json:"country,omitempty"`
	ExitIP         string `json:"exit_ip"`
	LatencyMs      int    `json:"latency_ms"`
	PreviousNode   string `json:"previous_node"`
	PreviousExitIP string `json:"previous_exit_ip"`
	Changed        bool   `json:"exit_ip_changed"`
	CountryFilter  string `json:"country_filter,omitempty"`
	CandidateDelay int    `json:"candidate_delay_ms"`
}

// Rotate picks the next lowest-latency healthy node (optionally filtered by
// country), switches to it and verifies the exit IP changed.
func (r *Router) Rotate(ctx context.Context, country string) (RotateResult, error) {
	country = strings.ToUpper(strings.TrimSpace(country))
	r.rotMu.Lock()
	defer r.rotMu.Unlock()
	r.mu.Lock()
	r.rotating = true
	prev := r.current
	prevIP := r.exitIP
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		r.rotating = false
		r.mu.Unlock()
	}()

	exclude := prev
	var last RotateResult
	var lastErr error
	for attempt := 0; attempt < 5; attempt++ {
		nd, delay, ok := r.pickHealthy(ctx, exclude, country)
		if !ok {
			if attempt == 0 {
				if country != "" {
					return RotateResult{}, &httpError{Code: http.StatusNotFound, Msg: "no healthy node matching country " + country}
				}
				return RotateResult{}, &httpError{Code: http.StatusServiceUnavailable, Msg: "no healthy candidate node found"}
			}
			break
		}
		ip, lat, err := r.selectNode(ctx, nd)
		if err != nil {
			lastErr = err
			r.logf("rotate: candidate %s failed: %v", nd.ID, err)
			exclude = nd.ID
			continue
		}
		last = RotateResult{
			Node: nd.ID, Type: nd.Type, Server: fmt.Sprintf("%s:%d", nd.Server, nd.Port),
			Country: nd.Country, ExitIP: ip, LatencyMs: lat, PreviousNode: prev,
			PreviousExitIP: prevIP, Changed: prevIP == "" || ip != prevIP,
			CountryFilter: country, CandidateDelay: delay,
		}
		if last.Changed {
			r.logf("rotate: %s -> %s exit_ip %s -> %s latency=%dms", prev, nd.ID, prevIP, ip, lat)
			return last, nil
		}
		r.logf("rotate: %s exit ip unchanged (%s); trying another node", nd.ID, ip)
		exclude = nd.ID
	}
	if last.Node != "" {
		return last, nil
	}
	if lastErr == nil {
		lastErr = errors.New("no candidate could be selected")
	}
	return RotateResult{}, &httpError{Code: http.StatusBadGateway, Msg: lastErr.Error()}
}

// MatchCountry reports whether nd matches a country filter: its guessed
// country, or an ISO token in its original name.
func MatchCountry(nd nodes.Node, country string) bool {
	country = strings.ToUpper(country)
	if country == "" {
		return true
	}
	if nd.Country == country {
		return true
	}
	return nodes.NameHasCountry(nd.OrigName, country)
}

func sameIDs(a, b []nodes.Node) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].ID != b[i].ID || a[i].Key != b[i].Key {
			return false
		}
	}
	return true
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

func randomSecret() string {
	b := make([]byte, 16)
	if _, err := randRead(b); err != nil {
		return fmt.Sprintf("secret-%d", time.Now().UnixNano())
	}
	return fmt.Sprintf("%x", b)
}
