package config

import (
	"os"
	"path/filepath"
	"testing"
)

func writeTemp(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoadValid(t *testing.T) {
	p := writeTemp(t, `
listen: ":9886"
stale_timeout: 5s
table_timeout: 2s
interface: eth0
streams:
  - name: bbc_one
    group: 239.1.1.1
    port: 5000
    source_ip: 10.0.0.1
    channel_label: "BBC One HD"
  - name: itv
    group: 239.1.1.2
    port: 5000
`)
	cfg, err := Load(p)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Listen != ":9886" {
		t.Errorf("Listen = %q", cfg.Listen)
	}
	if len(cfg.Streams) != 2 {
		t.Fatalf("streams = %d, want 2", len(cfg.Streams))
	}
	if cfg.Streams[0].SourceIP != "10.0.0.1" {
		t.Errorf("source_ip = %q", cfg.Streams[0].SourceIP)
	}
	if cfg.Streams[1].SourceIP != "" {
		t.Errorf("itv source_ip should be empty (ASM), got %q", cfg.Streams[1].SourceIP)
	}
}

func TestLoadDefaults(t *testing.T) {
	p := writeTemp(t, `
streams:
  - name: a
    group: 239.1.1.1
    port: 5000
`)
	cfg, err := Load(p)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Listen != ":9886" {
		t.Errorf("default Listen = %q, want :9886", cfg.Listen)
	}
	if cfg.StaleTimeout.Seconds() != 5 {
		t.Errorf("default StaleTimeout = %v, want 5s", cfg.StaleTimeout)
	}
	if cfg.RejoinAfter.Seconds() != 30 {
		t.Errorf("default RejoinAfter = %v, want 30s", cfg.RejoinAfter)
	}
}

func TestLoadParsesRejoinAfter(t *testing.T) {
	p := writeTemp(t, `
rejoin_after: 10s
streams:
  - name: a
    group: 239.1.1.1
    port: 5000
`)
	cfg, err := Load(p)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.RejoinAfter.Seconds() != 10 {
		t.Errorf("RejoinAfter = %v, want 10s", cfg.RejoinAfter)
	}
}

func TestValidateRejectsBadGroup(t *testing.T) {
	p := writeTemp(t, `
streams:
  - name: a
    group: not-an-ip
    port: 5000
`)
	if _, err := Load(p); err == nil {
		t.Fatal("expected error for invalid group address")
	}
}

func TestValidateRejectsNonMulticast(t *testing.T) {
	p := writeTemp(t, `
streams:
  - name: a
    group: 10.0.0.1
    port: 5000
`)
	if _, err := Load(p); err == nil {
		t.Fatal("expected error for non-multicast group")
	}
}

func TestValidateRejectsDuplicateName(t *testing.T) {
	p := writeTemp(t, `
streams:
  - name: a
    group: 239.1.1.1
    port: 5000
  - name: a
    group: 239.1.1.2
    port: 5000
`)
	if _, err := Load(p); err == nil {
		t.Fatal("expected error for duplicate stream name")
	}
}
