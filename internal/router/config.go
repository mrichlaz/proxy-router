package router

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Config holds every tunable of the router. Defaults are applied in LoadConfig.
type Config struct {
	ControlAddr       string // ":7891"
	MixedPort         int    // 7890
	ControllerAddr    string // "127.0.0.1:9090"
	Sources           string
	RefreshInterval   time.Duration
	ProbeInterval     time.Duration
	ProbeTimeout      time.Duration
	NodeTimeout       time.Duration
	FetchTimeout      time.Duration
	ProbeURL          string
	DelayURL          string
	FailThreshold     int
	MaxNodes          int
	RotateBatch       int
	RotateConcurrency int
	RotateBatches     int
	DataDir           string
	MihomoBin         string
	Secret            string
	GroupName         string
}

// LoadConfig reads the environment, applying documented defaults.
func LoadConfig(getenv func(string) string) (Config, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	c := Config{
		MixedPort:         7890,
		ControllerAddr:    "127.0.0.1:9090",
		Sources:           "",
		RefreshInterval:   3 * time.Hour,
		ProbeInterval:     60 * time.Second,
		ProbeTimeout:      8 * time.Second,
		NodeTimeout:       5 * time.Second,
		FetchTimeout:      30 * time.Second,
		ProbeURL:          "https://api.ipify.org",
		DelayURL:          "http://www.gstatic.com/generate_204",
		FailThreshold:     2,
		MaxNodes:          2000,
		RotateBatch:       24,
		RotateConcurrency: 16,
		RotateBatches:     3,
		DataDir:           "/data",
		MihomoBin:         "mihomo",
		Secret:            "",
		GroupName:         "ROUTER",
	}
	var err error
	if v := getenv("SOURCES"); v != "" {
		c.Sources = v
	}
	if v := getenv("CONTROL_ADDR"); v != "" {
		c.ControlAddr = v
	} else {
		port := getenv("CONTROL_PORT")
		if port == "" {
			port = "7891"
		}
		if _, e := strconv.Atoi(port); e != nil {
			return c, fmt.Errorf("CONTROL_PORT %q: not a number", port)
		}
		c.ControlAddr = ":" + port
	}
	if v := getenv("MIXED_PORT"); v != "" {
		if c.MixedPort, err = strconv.Atoi(v); err != nil {
			return c, fmt.Errorf("MIXED_PORT %q: not a number", v)
		}
	}
	if v := getenv("CONTROLLER_PORT"); v != "" {
		if _, e := strconv.Atoi(v); e != nil {
			return c, fmt.Errorf("CONTROLLER_PORT %q: not a number", v)
		}
		c.ControllerAddr = "127.0.0.1:" + v
	}
	if c.RefreshInterval, err = dur(getenv, "REFRESH_INTERVAL", c.RefreshInterval); err != nil {
		return c, err
	}
	if c.ProbeInterval, err = dur(getenv, "PROBE_INTERVAL", c.ProbeInterval); err != nil {
		return c, err
	}
	if c.ProbeTimeout, err = dur(getenv, "PROBE_TIMEOUT", c.ProbeTimeout); err != nil {
		return c, err
	}
	if c.NodeTimeout, err = dur(getenv, "NODE_TIMEOUT", c.NodeTimeout); err != nil {
		return c, err
	}
	if c.FetchTimeout, err = dur(getenv, "FETCH_TIMEOUT", c.FetchTimeout); err != nil {
		return c, err
	}
	if v := getenv("PROBE_URL"); v != "" {
		c.ProbeURL = v
	}
	if v := getenv("DELAY_URL"); v != "" {
		c.DelayURL = v
	}
	if c.FailThreshold, err = integer(getenv, "FAIL_THRESHOLD", c.FailThreshold, 1); err != nil {
		return c, err
	}
	if c.MaxNodes, err = integer(getenv, "MAX_NODES", c.MaxNodes, 0); err != nil {
		return c, err
	}
	if c.RotateBatch, err = integer(getenv, "ROTATE_BATCH", c.RotateBatch, 1); err != nil {
		return c, err
	}
	if c.RotateConcurrency, err = integer(getenv, "ROTATE_CONCURRENCY", c.RotateConcurrency, 1); err != nil {
		return c, err
	}
	if c.RotateBatches, err = integer(getenv, "ROTATE_BATCHES", c.RotateBatches, 1); err != nil {
		return c, err
	}
	if v := getenv("DATA_DIR"); v != "" {
		c.DataDir = v
	}
	if v := getenv("MIHOMO_BIN"); v != "" {
		c.MihomoBin = v
	}
	if v := getenv("MIHOMO_SECRET"); v != "" {
		c.Secret = v
	}
	if v := getenv("GROUP_NAME"); v != "" {
		c.GroupName = v
	}
	return c, nil
}

func dur(getenv func(string) string, key string, def time.Duration) (time.Duration, error) {
	v := strings.TrimSpace(getenv(key))
	if v == "" {
		return def, nil
	}
	if n, err := strconv.Atoi(v); err == nil {
		return time.Duration(n) * time.Second, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return def, fmt.Errorf("%s %q: %v", key, v, err)
	}
	return d, nil
}

func integer(getenv func(string) string, key string, def, min int) (int, error) {
	v := strings.TrimSpace(getenv(key))
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return def, fmt.Errorf("%s %q: not a number", key, v)
	}
	if n < min {
		return def, fmt.Errorf("%s %d: must be >= %d", key, n, min)
	}
	return n, nil
}

func (c Config) configPath() string  { return filepath.Join(c.DataDir, "config.yaml") }
func (c Config) validateDir() string { return filepath.Join(c.DataDir, "validate") }
func (c Config) mixedAddr() string   { return fmt.Sprintf("127.0.0.1:%d", c.MixedPort) }
