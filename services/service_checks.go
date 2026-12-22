package services

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const serviceCheckConfigPollInterval = 10 * time.Second
const maxServiceCommandOutput = 4 * 1024
const certificateExpiryWarning = 7 * 24 * time.Hour

type ServiceCheckConfig struct {
	ID              int    `json:"id"`
	Name            string `json:"name"`
	Kind            string `json:"kind"`
	Target          string `json:"target"`
	TimeoutSeconds  int    `json:"timeout_seconds"`
	IntervalSeconds int    `json:"interval_seconds"`
	RunRequestedAt  int64  `json:"run_requested_at"`
}

type ServiceCheckResult struct {
	ID             int    `json:"id"`
	OK             bool   `json:"ok"`
	Error          string `json:"error,omitempty"`
	ResponseMs     int    `json:"response_ms,omitempty"`
	RunRequestedAt int64  `json:"run_requested_at"`
	SampleID       string `json:"sample_id,omitempty"`
}

type serviceCheckConfigEnvelope struct {
	ServiceChecks []ServiceCheckConfig `json:"service_checks"`
}

var serviceCheckState struct {
	sync.RWMutex
	configs []ServiceCheckConfig
}

var serviceCheckRuntime struct {
	sync.Mutex
	lastRun     map[int]time.Time
	lastForce   map[int]int64
	lastResults map[int]ServiceCheckResult
}

func ServiceChecksEndpoint(raw string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
	trimmed = strings.TrimSuffix(trimmed, "/api/v1/metrics")
	return trimmed + "/api/v1/agent/service-checks/"
}

func fetchServiceChecks(configURL, token string) ([]ServiceCheckConfig, error) {
	req, err := http.NewRequest(http.MethodGet, configURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Agent-Token", token)
	resp, err := DoRequest(req, 5*time.Second)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("service checks config returned HTTP %d", resp.StatusCode)
	}
	var envelope serviceCheckConfigEnvelope
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, fmt.Errorf("decode service checks config: %w", err)
	}
	return envelope.ServiceChecks, nil
}

func storeServiceCheckConfigs(configs []ServiceCheckConfig) {
	serviceCheckState.Lock()
	serviceCheckState.configs = append([]ServiceCheckConfig(nil), configs...)
	serviceCheckState.Unlock()
}

func currentServiceCheckConfigs() []ServiceCheckConfig {
	serviceCheckState.RLock()
	defer serviceCheckState.RUnlock()
	return append([]ServiceCheckConfig(nil), serviceCheckState.configs...)
}

func startServiceCheckConfigPoller(configURL, token string, interval time.Duration) {
	go func() {
		refresh := func() {
			configs, err := fetchServiceChecks(configURL, token)
			if err != nil {
				fmt.Printf(" [⚠️ SERVICE CHECKS] config fetch failed: %v\\n", err)
				return
			}
			storeServiceCheckConfigs(configs)
		}
		refresh()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for range ticker.C {
			refresh()
		}
	}()
}

func parseTCPTarget(target string) (string, string, error) {
	target = strings.TrimSpace(target)
	if target == "" {
		return "", "", fmt.Errorf("empty TCP target")
	}
	if !strings.Contains(target, ":") {
		port, err := strconv.Atoi(target)
		if err != nil || port < 1 || port > 65535 {
			return "", "", fmt.Errorf("invalid TCP port %q", target)
		}
		return "127.0.0.1", strconv.Itoa(port), nil
	}
	host, portText, err := net.SplitHostPort(target)
	if err != nil {
		return "", "", fmt.Errorf("invalid TCP target %q: %w", target, err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil || port < 1 || port > 65535 {
		return "", "", fmt.Errorf("invalid TCP port in %q", target)
	}
	if host == "" {
		host = "127.0.0.1"
	}
	return host, strconv.Itoa(port), nil
}

func parseSSLTarget(target string) (string, string, error) {
	target = strings.TrimSpace(target)
	if target == "" {
		return "", "", fmt.Errorf("empty SSL target")
	}
	if !strings.Contains(target, ":") {
		return target, "443", nil
	}
	host, port, err := net.SplitHostPort(target)
	if err != nil {
		return "", "", fmt.Errorf("invalid SSL target %q: %w", target, err)
	}
	if host == "" {
		return "", "", fmt.Errorf("empty SSL host")
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return "", "", fmt.Errorf("invalid SSL port in %q", target)
	}
	return host, port, nil
}

func shortCommandError(err error, timeout time.Duration) string {
	if err == nil {
		return ""
	}
	if errorsIsDeadline(err) {
		return fmt.Sprintf("timeout after %s", timeout)
	}
	text := strings.TrimSpace(err.Error())
	if len(text) > 200 {
		text = text[:200]
	}
	return text
}

func ProbeServiceCheck(kind, target string, timeout time.Duration) (bool, int, string) {
	if timeout <= 0 {
		timeout = 3 * time.Second
	}
	target = strings.TrimSpace(target)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	started := time.Now()

	var err error
	var output string
	switch strings.ToLower(kind) {
	case "service", "windows_service", "systemd", "rc":
		if target == "" || strings.HasPrefix(target, "-") {
			err = fmt.Errorf("invalid service target")
			break
		}
		output, err = runServiceCommand(ctx, "sc", "query", target)
		if err == nil && !strings.Contains(strings.ToUpper(output), "RUNNING") {
			err = fmt.Errorf("service is not RUNNING")
		}
	case "tcp":
		host, port, parseErr := parseTCPTarget(target)
		if parseErr != nil {
			err = parseErr
			break
		}
		conn, dialErr := (&net.Dialer{Timeout: timeout}).DialContext(ctx, "tcp", net.JoinHostPort(host, port))
		if dialErr != nil {
			err = dialErr
		} else {
			_ = conn.Close()
		}
	case "process":
		if target == "" || strings.HasPrefix(target, "-") {
			err = fmt.Errorf("invalid process target")
			break
		}
		name := filepath.Base(target)
		if !strings.HasSuffix(strings.ToLower(name), ".exe") {
			name += ".exe"
		}
		output, err = runServiceCommand(ctx, "tasklist", "/FI", "IMAGENAME eq "+name, "/NH")
		if err == nil {
			upper := strings.ToUpper(output)
			if !strings.Contains(upper, strings.ToUpper(name)) || strings.Contains(upper, "INFO: NO TASKS") {
				err = fmt.Errorf("process not found")
			}
		}
	case "ssl", "https", "cert":
		host, port, parseErr := parseSSLTarget(target)
		if parseErr != nil {
			err = parseErr
			break
		}
		dialer := &net.Dialer{Timeout: timeout}
		conn, dialErr := tls.DialWithDialer(dialer, "tcp", net.JoinHostPort(host, port), &tls.Config{ServerName: host})
		if dialErr != nil {
			err = dialErr
			break
		}
		defer conn.Close()
		if len(conn.ConnectionState().PeerCertificates) == 0 {
			err = fmt.Errorf("server returned no certificate")
			break
		}
		cert := conn.ConnectionState().PeerCertificates[0]
		remaining := time.Until(cert.NotAfter)
		if time.Now().After(cert.NotAfter) {
			err = fmt.Errorf("certificate expired at %s", cert.NotAfter.Format(time.RFC3339))
		} else if remaining < certificateExpiryWarning {
			err = fmt.Errorf("certificate expires in %s", remaining.Round(time.Hour))
		}
	default:
		err = fmt.Errorf("unsupported service check kind %q", kind)
	}

	ms := int(time.Since(started).Milliseconds())
	if err != nil {
		clean := strings.Join(strings.Fields(output), " ")
		message := shortCommandError(err, timeout)
		if ctx.Err() == context.DeadlineExceeded {
			message = fmt.Sprintf("timeout after %s", timeout)
		}
		if clean != "" {
			message = clean + ": " + message
		}
		if len(message) > 400 {
			message = message[:400]
		}
		return false, ms, message
	}
	return true, ms, ""
}

type limitedBuffer struct {
	bytes.Buffer
	limit int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if remaining := b.limit - b.Len(); remaining > 0 {
		if len(p) > remaining {
			_, _ = b.Buffer.Write(p[:remaining])
		} else {
			_, _ = b.Buffer.Write(p)
		}
	}
	return len(p), nil
}

func runServiceCommand(ctx context.Context, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var output limitedBuffer
	output.limit = maxServiceCommandOutput
	cmd.Stdout = &output
	cmd.Stderr = &output
	cmd.WaitDelay = time.Second
	returnOutput := cmd.Run()
	return output.String(), returnOutput
}

func errorsIsDeadline(err error) bool {
	type timeout interface{ Timeout() bool }
	if e, ok := err.(timeout); ok {
		return e.Timeout()
	}
	return false
}

func collectServiceCheckResults() []ServiceCheckResult {
	return collectServiceCheckResultsAt(time.Now())
}

func collectServiceCheckResultsAt(now time.Time) []ServiceCheckResult {
	configs := currentServiceCheckConfigs()
	if len(configs) == 0 {
		return nil
	}
	serviceCheckRuntime.Lock()
	defer serviceCheckRuntime.Unlock()
	if serviceCheckRuntime.lastRun == nil {
		serviceCheckRuntime.lastRun = map[int]time.Time{}
	}
	if serviceCheckRuntime.lastForce == nil {
		serviceCheckRuntime.lastForce = map[int]int64{}
	}
	if serviceCheckRuntime.lastResults == nil {
		serviceCheckRuntime.lastResults = map[int]ServiceCheckResult{}
	}
	results := make([]ServiceCheckResult, 0, len(configs))
	batchStarted := time.Now()
	for _, config := range configs {
		interval := time.Duration(config.IntervalSeconds) * time.Second
		if interval <= 0 {
			interval = 60 * time.Second
		}
		force := config.RunRequestedAt > 0 && serviceCheckRuntime.lastForce[config.ID] != config.RunRequestedAt
		lastRun := serviceCheckRuntime.lastRun[config.ID]
		if lastRun.IsZero() || now.Sub(lastRun) >= interval || force {
			timeout := time.Duration(config.TimeoutSeconds) * time.Second
			if timeout <= 0 {
				timeout = 3 * time.Second
			}
			ok, responseMs, errMsg := ProbeServiceCheck(config.Kind, config.Target, timeout)
			serviceCheckRuntime.lastResults[config.ID] = ServiceCheckResult{
				ID: config.ID, OK: ok, Error: errMsg, ResponseMs: responseMs,
				RunRequestedAt: config.RunRequestedAt,
				SampleID:       fmt.Sprintf("%d-%d", time.Now().UnixNano(), config.ID),
			}
			serviceCheckRuntime.lastRun[config.ID] = now.Add(time.Since(batchStarted))
			if config.RunRequestedAt > 0 {
				serviceCheckRuntime.lastForce[config.ID] = config.RunRequestedAt
			}
		}
		if result, ok := serviceCheckRuntime.lastResults[config.ID]; ok {
			results = append(results, result)
		}
	}
	return results
}
