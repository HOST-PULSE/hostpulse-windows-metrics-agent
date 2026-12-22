package services

import (
	"crypto/tls"
	"net"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestServiceChecksEndpoint(t *testing.T) {
	got := ServiceChecksEndpoint("https://hostpulse.link/api/v1/metrics/")
	want := "https://hostpulse.link/api/v1/agent/service-checks/"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestParseTargets(t *testing.T) {
	host, port, err := parseTCPTarget("8080")
	if err != nil || host != "127.0.0.1" || port != "8080" {
		t.Fatalf("tcp target: %q:%q %v", host, port, err)
	}
	host, port, err = parseSSLTarget("example.com")
	if err != nil || host != "example.com" || port != "443" {
		t.Fatalf("ssl target: %q:%q %v", host, port, err)
	}
	host, port, err = parseSSLTarget("example.com:8443")
	if err != nil || host != "example.com" || port != "8443" {
		t.Fatalf("ssl target: %q:%q %v", host, port, err)
	}
}

func TestProbeTCP(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		conn, err := ln.Accept()
		if err == nil {
			_ = conn.Close()
		}
	}()
	ok, _, msg := ProbeServiceCheck("tcp", ln.Addr().String(), time.Second)
	if !ok || msg != "" {
		t.Fatalf("tcp probe = %v, %q", ok, msg)
	}
}

func TestProbeSSLWithTLSServer(t *testing.T) {
	srv := httptest.NewTLSServer(nil)
	defer srv.Close()
	cert := srv.Certificate()
	if cert == nil {
		t.Fatal("test TLS certificate is nil")
	}
	addr := srv.Listener.Addr().String()
	host, port, _ := net.SplitHostPort(addr)
	ok, _, msg := ProbeServiceCheck("ssl", host+":"+port, time.Second)
	if ok || !strings.Contains(msg, "x509") {
		t.Fatalf("ssl probe = %v, %q; expected certificate validation error", ok, msg)
	}

	// The implementation uses normal certificate verification and ServerName.
	// Verify the test endpoint itself is TLS-capable with its certificate.
	conn, err := tls.Dial("tcp", addr, &tls.Config{InsecureSkipVerify: true, ServerName: host})
	if err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
}

func TestServiceCheckSchedule(t *testing.T) {
	serviceCheckRuntime.Lock()
	serviceCheckRuntime.lastRun = map[int]time.Time{}
	serviceCheckRuntime.lastForce = map[int]int64{}
	serviceCheckRuntime.lastResults = map[int]ServiceCheckResult{}
	serviceCheckRuntime.Unlock()
	defer storeServiceCheckConfigs(nil)

	storeServiceCheckConfigs([]ServiceCheckConfig{{ID: 1, Kind: "unknown", IntervalSeconds: 60}})
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	first := collectServiceCheckResultsAt(now)
	inside := collectServiceCheckResultsAt(now.Add(30 * time.Second))
	if len(first) != 1 || len(inside) != 1 || first[0].SampleID != inside[0].SampleID {
		t.Fatal("interval result was not cached")
	}
	forcedConfig := currentServiceCheckConfigs()
	forcedConfig[0].RunRequestedAt = 123
	storeServiceCheckConfigs(forcedConfig)
	forced := collectServiceCheckResultsAt(now.Add(31 * time.Second))
	if len(forced) != 1 || forced[0].SampleID == first[0].SampleID {
		t.Fatal("forced run did not create a new sample")
	}
}
