// Package mihomo supervises the mihomo process and talks to its REST
// controller (selection, delay probes, hot config reload).
package mihomo

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Client is a minimal mihomo external-controller client.
type Client struct {
	BaseURL string
	Secret  string
	HTTP    *http.Client
}

// NewClient builds a controller client for addr ("127.0.0.1:9090").
func NewClient(addr, secret string) *Client {
	return &Client{
		BaseURL: "http://" + addr,
		Secret:  secret,
		HTTP:    &http.Client{Timeout: 15 * time.Second},
	}
}

func (c *Client) do(ctx context.Context, method, path string, body any) (int, []byte, error) {
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, rdr)
	if err != nil {
		return 0, nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.Secret != "" {
		req.Header.Set("Authorization", "Bearer "+c.Secret)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, out, nil
}

// Version returns the mihomo version string; used as a readiness check.
func (c *Client) Version(ctx context.Context) (string, error) {
	code, body, err := c.do(ctx, http.MethodGet, "/version", nil)
	if err != nil {
		return "", err
	}
	if code != http.StatusOK {
		return "", fmt.Errorf("controller /version: HTTP %d: %s", code, snippet(body))
	}
	var v struct {
		Version string `json:"version"`
	}
	_ = json.Unmarshal(body, &v)
	return v.Version, nil
}

// Delay probes one proxy through mihomo and returns the delay in ms.
func (c *Client) Delay(ctx context.Context, name, probeURL string, timeoutMs int) (int, error) {
	p := "/proxies/" + url.PathEscape(name) + "/delay?timeout=" + fmt.Sprint(timeoutMs) + "&url=" + url.QueryEscape(probeURL)
	code, body, err := c.do(ctx, http.MethodGet, p, nil)
	if err != nil {
		return 0, err
	}
	if code != http.StatusOK {
		return 0, fmt.Errorf("delay %s: HTTP %d: %s", name, code, snippet(body))
	}
	var out struct {
		Delay int `json:"delay"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return 0, fmt.Errorf("delay %s: bad json: %w", name, err)
	}
	if out.Delay <= 0 {
		return 0, fmt.Errorf("delay %s: no delay reported", name)
	}
	return out.Delay, nil
}

// Select sets the selected proxy of a selector group.
func (c *Client) Select(ctx context.Context, group, name string) error {
	code, body, err := c.do(ctx, http.MethodPut, "/proxies/"+url.PathEscape(group), map[string]string{"name": name})
	if err != nil {
		return err
	}
	if code != http.StatusNoContent && code != http.StatusOK {
		return fmt.Errorf("select %s in %s: HTTP %d: %s", name, group, code, snippet(body))
	}
	return nil
}

// Selected reads the current selection of a selector group.
func (c *Client) Selected(ctx context.Context, group string) (string, error) {
	code, body, err := c.do(ctx, http.MethodGet, "/proxies/"+url.PathEscape(group), nil)
	if err != nil {
		return "", err
	}
	if code != http.StatusOK {
		return "", fmt.Errorf("get %s: HTTP %d: %s", group, code, snippet(body))
	}
	var out struct {
		Now string `json:"now"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return "", err
	}
	return out.Now, nil
}

// Reload hot-reloads the running mihomo from a config file (force=true).
func (c *Client) Reload(ctx context.Context, path string) error {
	code, body, err := c.do(ctx, http.MethodPut, "/configs?force=true", map[string]string{"path": path})
	if err != nil {
		return err
	}
	if code != http.StatusNoContent && code != http.StatusOK {
		return fmt.Errorf("reload: HTTP %d: %s", code, snippet(body))
	}
	return nil
}

func snippet(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 300 {
		s = s[:300]
	}
	return s
}

// Supervisor runs the mihomo process and restarts it if it exits.
type Supervisor struct {
	Bin        string
	DataDir    string
	ConfigPath string
	Logf       func(format string, args ...any)

	mu      sync.Mutex
	cmd     *exec.Cmd
	started time.Time
	pid     int
}

// TestConfig runs `mihomo -t -d <dir> -f <path>` and returns an error when the
// config is rejected. It uses its own data dir so it never touches the live
// cache.db.
func TestConfig(ctx context.Context, bin, dataDir, configPath string) error {
	cctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cctx, bin, "-t", "-d", dataDir, "-f", configPath)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("config test failed: %v: %s", err, tail(string(out), 500))
	}
	return nil
}

// Run supervises mihomo until ctx is cancelled. It blocks.
func (s *Supervisor) Run(ctx context.Context) {
	backoff := time.Second
	for {
		if ctx.Err() != nil {
			return
		}
		cmd := exec.Command(s.Bin, "-d", s.DataDir, "-f", s.ConfigPath)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			s.logf("mihomo: stdout pipe: %v", err)
			return
		}
		cmd.Stderr = cmd.Stdout
		if err := cmd.Start(); err != nil {
			s.logf("mihomo: start failed: %v", err)
			if !sleepCtx(ctx, backoff) {
				return
			}
			backoff = nextBackoff(backoff)
			continue
		}
		s.mu.Lock()
		s.cmd = cmd
		s.pid = cmd.Process.Pid
		s.started = time.Now()
		s.mu.Unlock()
		s.logf("mihomo: started pid=%d", cmd.Process.Pid)
		go s.pipe(stdout)

		waitErr := cmd.Wait()
		s.mu.Lock()
		s.pid = 0
		s.mu.Unlock()
		if ctx.Err() != nil {
			return
		}
		s.logf("mihomo: exited (%v) after %s; restarting in %s", waitErr, time.Since(s.started).Round(time.Second), backoff)
		if time.Since(s.started) > time.Minute {
			backoff = time.Second
		}
		if !sleepCtx(ctx, backoff) {
			return
		}
		backoff = nextBackoff(backoff)
	}
}

func (s *Supervisor) pipe(r io.Reader) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		s.logf("mihomo: %s", sc.Text())
	}
}

// PID returns the running mihomo pid, or 0.
func (s *Supervisor) PID() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pid
}

// Uptime returns how long the current mihomo process has been running.
func (s *Supervisor) Uptime() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pid == 0 {
		return 0
	}
	return time.Since(s.started)
}

// Stop terminates the running mihomo process group.
func (s *Supervisor) Stop() {
	s.mu.Lock()
	cmd := s.cmd
	s.mu.Unlock()
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if s.PID() == 0 {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	if s.PID() != 0 {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}

func (s *Supervisor) logf(format string, args ...any) {
	if s.Logf != nil {
		s.Logf(format, args...)
	}
}

func nextBackoff(d time.Duration) time.Duration {
	d *= 2
	if d > 30*time.Second {
		d = 30 * time.Second
	}
	return d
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

func tail(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) > n {
		return s[len(s)-n:]
	}
	return s
}
