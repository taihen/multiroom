// Package config loads and validates the multiroom YAML configuration.
package config

import (
	"fmt"
	"net"
	"os"
	"time"

	"gopkg.in/yaml.v3"
)

// Stream is one multicast channel to monitor.
type Stream struct {
	Name         string `yaml:"name"`
	Group        string `yaml:"group"`
	Port         int    `yaml:"port"`
	SourceIP     string `yaml:"source_ip"`     // empty => any-source (ASM) join
	ChannelLabel string `yaml:"channel_label"` // human label, exported as a metric label
}

// Config is the full exporter configuration.
type Config struct {
	Listen       string        `yaml:"listen"`
	Interface    string        `yaml:"interface"`
	StaleTimeout time.Duration `yaml:"stale_timeout"`
	TableTimeout time.Duration `yaml:"table_timeout"`
	RejoinAfter  time.Duration `yaml:"rejoin_after"` // re-dial (fresh IGMP join) after this much datagram silence
	Streams      []Stream      `yaml:"streams"`
}

// UnmarshalYAML decodes the config, parsing the human-friendly duration
// strings ("5s") that yaml.v3 cannot map onto time.Duration on its own.
//
// An absent or empty duration leaves the field at its zero value so that
// applyDefaults can fill it in.
func (c *Config) UnmarshalYAML(value *yaml.Node) error {
	// shadow mirrors Config but takes durations as raw strings.
	var shadow struct {
		Listen       string   `yaml:"listen"`
		Interface    string   `yaml:"interface"`
		StaleTimeout string   `yaml:"stale_timeout"`
		TableTimeout string   `yaml:"table_timeout"`
		RejoinAfter  string   `yaml:"rejoin_after"`
		Streams      []Stream `yaml:"streams"`
	}
	if err := value.Decode(&shadow); err != nil {
		return err
	}

	stale, err := parseDuration(shadow.StaleTimeout)
	if err != nil {
		return fmt.Errorf("stale_timeout: %w", err)
	}
	table, err := parseDuration(shadow.TableTimeout)
	if err != nil {
		return fmt.Errorf("table_timeout: %w", err)
	}
	rejoin, err := parseDuration(shadow.RejoinAfter)
	if err != nil {
		return fmt.Errorf("rejoin_after: %w", err)
	}

	c.Listen = shadow.Listen
	c.Interface = shadow.Interface
	c.StaleTimeout = stale
	c.TableTimeout = table
	c.RejoinAfter = rejoin
	c.Streams = shadow.Streams
	return nil
}

// parseDuration parses a duration string, treating empty as the zero value.
func parseDuration(s string) (time.Duration, error) {
	if s == "" {
		return 0, nil
	}
	return time.ParseDuration(s)
}

// Load reads, parses, defaults, and validates a config file.
func Load(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	var cfg Config
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	cfg.applyDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func (c *Config) applyDefaults() {
	if c.Listen == "" {
		c.Listen = ":9886"
	}
	if c.StaleTimeout == 0 {
		c.StaleTimeout = 5 * time.Second
	}
	if c.TableTimeout == 0 {
		c.TableTimeout = 2 * time.Second
	}
	if c.RejoinAfter == 0 {
		// A stream silent this long has almost certainly lost its switch-side
		// IGMP membership; a fresh join is the recovery. Well above any normal
		// inter-datagram gap, so a healthy stream never trips it.
		c.RejoinAfter = 30 * time.Second
	}
}

// Validate checks the whole config for structural errors (fail-fast).
func (c *Config) Validate() error {
	if len(c.Streams) == 0 {
		return fmt.Errorf("config: no streams defined")
	}
	seen := make(map[string]bool, len(c.Streams))
	for i, s := range c.Streams {
		if s.Name == "" {
			return fmt.Errorf("stream[%d]: name is required", i)
		}
		if seen[s.Name] {
			return fmt.Errorf("stream %q: duplicate name", s.Name)
		}
		seen[s.Name] = true
		ip := net.ParseIP(s.Group)
		if ip == nil {
			return fmt.Errorf("stream %q: group %q is not a valid IP", s.Name, s.Group)
		}
		if !ip.IsMulticast() {
			return fmt.Errorf("stream %q: group %q is not a multicast address", s.Name, s.Group)
		}
		if s.Port <= 0 || s.Port > 65535 {
			return fmt.Errorf("stream %q: port %d out of range", s.Name, s.Port)
		}
		if s.SourceIP != "" && net.ParseIP(s.SourceIP) == nil {
			return fmt.Errorf("stream %q: source_ip %q is not a valid IP", s.Name, s.SourceIP)
		}
	}
	return nil
}
