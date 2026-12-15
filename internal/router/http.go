package router

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

type httpError struct {
	Code int
	Msg  string
}

func (e *httpError) Error() string { return e.Msg }

// sourceStatus is the per-source block of GET /status.
type sourceStatus struct {
	Name        string     `json:"name"`
	LastOK      *time.Time `json:"last_ok"`
	AgeS        int64      `json:"age_s"`
	NodeCount   int        `json:"node_count"`
	Stale       bool       `json:"stale"`
	URLUsed     string     `json:"url_used"`
	LastError   string     `json:"last_error"`
	LastChanged *time.Time `json:"last_changed"`
	URLs        int        `json:"urls"`
}

// StatusResponse is the body of GET /status.
type StatusResponse struct {
	OK                  bool           `json:"ok"`
	CurrentNode         string         `json:"current_node"`
	CurrentType         string         `json:"current_type"`
	CurrentServer       string         `json:"current_server"`
	CurrentCountry      string         `json:"current_country,omitempty"`
	ExitIP              string         `json:"exit_ip"`
	LatencyMs           int            `json:"latency_ms"`
	LastProbe           *time.Time     `json:"last_probe"`
	ConsecutiveFailures int            `json:"consecutive_failures"`
	TotalNodes          int            `json:"total_nodes"`
	HealthyCount        int            `json:"healthy_count"`
	DeadCount           int            `json:"dead_count"`
	KnownNodes          int            `json:"known_nodes"`
	LastRefresh         *time.Time     `json:"last_refresh"`
	StaleAny            bool           `json:"stale_any"`
	MaxNodes            int            `json:"max_nodes"`
	MihomoPID           int            `json:"mihomo_pid"`
	MihomoUptimeS       int64          `json:"mihomo_uptime_s"`
	Rotating            bool           `json:"rotating"`
	LastError           string         `json:"last_error,omitempty"`
	UptimeS             int64          `json:"uptime_s"`
	Sources             []sourceStatus `json:"sources"`
}

func (r *Router) serveControl(ctx context.Context) error {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", r.handleHealthz)
	mux.HandleFunc("/status", r.handleStatus)
	mux.HandleFunc("/rotate", r.handleRotate)
	mux.HandleFunc("/nodes", r.handleNodes)
	mux.HandleFunc("/refresh", r.handleRefresh)
	srv := &http.Server{
		Addr:              r.cfg.ControlAddr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	r.logf("control API listening on %s", r.cfg.ControlAddr)
	select {
	case <-ctx.Done():
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
		return nil
	case err := <-errc:
		return err
	}
}

func (r *Router) handleHealthz(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodGet && req.Method != http.MethodHead {
		writeErr(w, http.StatusMethodNotAllowed, "GET only")
		return
	}
	r.mu.RLock()
	cur := r.current
	ok := r.sup.PID() != 0 && cur != ""
	r.mu.RUnlock()
	code := http.StatusOK
	if !ok {
		code = http.StatusServiceUnavailable
	}
	writeJSON(w, code, map[string]any{"ok": ok, "current_node": cur, "mihomo_pid": r.sup.PID()})
}

func (r *Router) handleStatus(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "GET only")
		return
	}
	writeJSON(w, http.StatusOK, r.Status())
}

// Status snapshots the router state.
func (r *Router) Status() StatusResponse {
	now := time.Now()
	r.mu.RLock()
	defer r.mu.RUnlock()
	st := StatusResponse{
		OK:                  r.sup.PID() != 0 && r.current != "",
		CurrentNode:         r.current,
		ExitIP:              r.exitIP,
		LatencyMs:           r.latencyMs,
		ConsecutiveFailures: r.consecFails,
		TotalNodes:          len(r.nodes),
		MaxNodes:            r.cfg.MaxNodes,
		MihomoPID:           r.sup.PID(),
		MihomoUptimeS:       int64(r.sup.Uptime().Seconds()),
		Rotating:            r.rotating,
		LastError:           r.lastError,
		UptimeS:             int64(now.Sub(r.startedAt).Seconds()),
	}
	if cur, ok := r.index[r.current]; ok {
		n := r.nodes[cur]
		st.CurrentType = n.Type
		st.CurrentServer = fmt.Sprintf("%s:%d", n.Server, n.Port)
		st.CurrentCountry = n.Country
	}
	if !r.lastProbe.IsZero() {
		t := r.lastProbe
		st.LastProbe = &t
	}
	if !r.lastRefresh.IsZero() {
		t := r.lastRefresh
		st.LastRefresh = &t
	}
	for _, h := range r.health {
		st.KnownNodes++
		switch h.Status {
		case "healthy":
			st.HealthyCount++
		case "dead":
			st.DeadCount++
		}
	}
	for _, s := range r.srcs {
		ss := sourceStatus{
			Name:      s.Name,
			NodeCount: len(s.Nodes),
			Stale:     s.Stale,
			URLUsed:   s.URLUsed,
			LastError: s.LastError,
			URLs:      len(s.URLs),
		}
		if !s.LastOK.IsZero() {
			t := s.LastOK
			ss.LastOK = &t
			ss.AgeS = int64(now.Sub(t).Seconds())
		}
		if !s.LastChanged.IsZero() {
			t := s.LastChanged
			ss.LastChanged = &t
		}
		if s.Stale {
			st.StaleAny = true
		}
		st.Sources = append(st.Sources, ss)
	}
	return st
}

func (r *Router) handleRotate(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	country := req.URL.Query().Get("country")
	ctx, cancel := context.WithTimeout(context.WithoutCancel(req.Context()), 90*time.Second)
	defer cancel()
	res, err := r.Rotate(ctx, country)
	if err != nil {
		var he *httpError
		if errors.As(err, &he) {
			writeErr(w, he.Code, he.Msg)
			return
		}
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

type nodeView struct {
	Name      string     `json:"name"`
	Type      string     `json:"type"`
	Server    string     `json:"server"`
	Port      int        `json:"port"`
	Country   string     `json:"country,omitempty"`
	Source    string     `json:"source"`
	Status    string     `json:"status"`
	LatencyMs int        `json:"latency_ms"`
	LastCheck *time.Time `json:"last_check,omitempty"`
	Current   bool       `json:"current"`
}

func (r *Router) handleNodes(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "GET only")
		return
	}
	q := req.URL.Query()
	status := strings.ToLower(q.Get("status"))
	country := strings.ToUpper(q.Get("country"))
	limit := 200
	if v := q.Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = n
		}
	}
	if limit > 5000 {
		limit = 5000
	}
	offset := 0
	if v := q.Get("offset"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			offset = n
		}
	}
	r.mu.RLock()
	nodesCopy := r.nodes
	health := r.health
	current := r.current
	r.mu.RUnlock()

	views := make([]nodeView, 0, len(nodesCopy))
	for _, n := range nodesCopy {
		if country != "" && !MatchCountry(n, country) {
			continue
		}
		v := nodeView{
			Name: n.ID, Type: n.Type, Server: n.Server, Port: n.Port,
			Country: n.Country, Source: n.Source, Status: "unknown", Current: n.ID == current,
		}
		if h, ok := health[n.ID]; ok {
			v.Status = h.Status
			v.LatencyMs = h.LatencyMs
			if !h.LastCheck.IsZero() {
				t := h.LastCheck
				v.LastCheck = &t
			}
		}
		if status != "" && v.Status != status {
			continue
		}
		views = append(views, v)
	}
	if q.Get("sort") == "latency" {
		sort.SliceStable(views, func(i, j int) bool {
			if views[i].Status != views[j].Status {
				return views[i].Status == "healthy"
			}
			return views[i].LatencyMs < views[j].LatencyMs
		})
	}
	total := len(views)
	if offset > total {
		offset = total
	}
	end := offset + limit
	if end > total {
		end = total
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"total": total, "offset": offset, "limit": limit, "nodes": views[offset:end],
	})
}

func (r *Router) handleRefresh(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(req.Context()), 120*time.Second)
	defer cancel()
	changed, total := r.refreshOnce(ctx)
	applied := false
	var applyErr string
	if changed && total > 0 {
		if err := r.applyNodes(ctx, true); err != nil {
			applyErr = err.Error()
			r.setLastError(applyErr)
		} else {
			applied = true
		}
	}
	st := r.Status()
	writeJSON(w, http.StatusOK, map[string]any{
		"changed": changed, "total_source_nodes": total, "applied": applied,
		"apply_error": applyErr, "total_nodes": st.TotalNodes, "mihomo_pid": st.MihomoPID,
		"sources": st.Sources,
	})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]any{"error": msg})
}
