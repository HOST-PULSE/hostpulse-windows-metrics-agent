package services

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// APIClient — готовый клиент с автовыбором ближайшего Edge-узла для всего пакета services
var APIClient *http.Client = &http.Client{Timeout: 10 * time.Second}

// EdgeRouter управляет выбором ближайшего живого Edge-узла и прозрачно подменяет хост в HTTP-запросах
type EdgeRouter struct {
	scheme        string
	baseHost      string
	candidates    []string
	activeHost    atomic.Value // хранит string (текущий лучший хост)
	activeRTT     atomic.Int64 // хранит время ответа текущего узла в наносекундах
	healthyHosts  atomic.Value // []string, узлы, успешно прошедшие последний probe
	pingClient    *http.Client
	baseTransport http.RoundTripper
	probeMu       sync.Mutex
	stopCh        chan struct{}
	stopOnce      sync.Once
}

// normalizeHost убирает стандартные порты :80 и :443 для точного сравнения хостов
func normalizeHost(host string, scheme string) string {
	if scheme == "https" {
		return strings.TrimSuffix(host, ":443")
	}
	if scheme == "http" {
		return strings.TrimSuffix(host, ":80")
	}
	return host
}

// NewEdgeRouter создает роутер, выполняет первый синхронный замер пинга и запускает фоновый мониторинг
func NewEdgeRouter(rawURL string, nodeCount int, checkInterval time.Duration) *EdgeRouter {
	if !strings.HasPrefix(rawURL, "http://") && !strings.HasPrefix(rawURL, "https://") {
		rawURL = "https://" + rawURL
	}

	parsed, err := url.Parse(rawURL)
	scheme := "https"
	baseHost := "hostpulse.link"
	if err == nil && parsed.Host != "" {
		if parsed.Scheme != "" {
			scheme = parsed.Scheme
		}
		baseHost = normalizeHost(parsed.Host, scheme)
	}

	// Генерируем список кандидатов: api1.<baseHost> ... apiN.<baseHost>
	candidates := make([]string, 0, nodeCount)
	for i := 1; i <= nodeCount; i++ {
		candidates = append(candidates, fmt.Sprintf("api%d.%s", i, baseHost))
	}

	er := &EdgeRouter{
		scheme:        scheme,
		baseHost:      baseHost,
		candidates:    candidates,
		baseTransport: http.DefaultTransport,
		stopCh:        make(chan struct{}),
		pingClient: &http.Client{
			Timeout: 5 * time.Second,
			Transport: &http.Transport{
				MaxIdleConns:        20,
				MaxIdleConnsPerHost: 2,
				IdleConnTimeout:     90 * time.Second,
			},
		},
	}

	// По умолчанию ставим базовый хост (фолбэк, если все api1..apiN недоступны)
	er.activeHost.Store(baseHost)
	er.activeRTT.Store(int64(10 * time.Second))
	er.healthyHosts.Store([]string{})

	// 1. Синхронный замер при старте, чтобы первый же запрос полетел на лучший узел
	er.probeAndSelect()

	// 2. Фоновая горутина периодической проверки
	if checkInterval > 0 {
		go er.backgroundLoop(checkInterval)
	}

	return er
}

// Stop корректно завершает фоновый цикл опроса узлов
func (er *EdgeRouter) Stop() {
	er.stopOnce.Do(func() {
		close(er.stopCh)
	})
}

func InitEdgeClient(rawURL string, nodeCount int, checkInterval time.Duration) *EdgeRouter {
	router := NewEdgeRouter(rawURL, nodeCount, checkInterval)
	APIClient = router.NewHTTPClient(10 * time.Second)
	return router
}

// NewHTTPClient возвращает готовый *http.Client, который автоматически маршрутизирует запросы на лучший узел
func (er *EdgeRouter) NewHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout:   timeout,
		Transport: er, // EdgeRouter реализует интерфейс http.RoundTripper
	}
}

// GetActiveHost возвращает текущий выбранный хост (для логов или отладки)
func (er *EdgeRouter) GetActiveHost() string {
	if v := er.activeHost.Load(); v != nil {
		return v.(string)
	}
	return er.baseHost
}

// RoundTrip перехватывает любой исходящий HTTP-запрос и подменяет Host на лучший живой узел.
func (er *EdgeRouter) RoundTrip(req *http.Request) (*http.Response, error) {
	var body []byte
	hasBody := req.Body != nil
	if hasBody {
		var err error
		body, err = io.ReadAll(req.Body)
		_ = req.Body.Close()
		if err != nil {
			return nil, err
		}
		req.Body = io.NopCloser(bytes.NewReader(body))
		req.ContentLength = int64(len(body))
		req.GetBody = func() (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(body)), nil
		}
	}

	requestHost := normalizeHost(req.URL.Host, er.scheme)
	if requestHost != er.baseHost {
		return er.baseTransport.RoundTrip(req)
	}

	bestHost := er.GetActiveHost()
	firstReq := er.requestForHost(req, bestHost, body, hasBody)
	resp, err := er.baseTransport.RoundTrip(firstReq)
	if !isGatewayFailure(resp, err) {
		return resp, err
	}

	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	go er.probeAndSelect()

	reserveHost := er.healthyReserve(bestHost)
	if reserveHost == bestHost {
		reserveHost = er.baseHost
	}
	retryReq := er.requestForHost(req, reserveHost, body, hasBody)
	return er.baseTransport.RoundTrip(retryReq)
}

func isGatewayFailure(resp *http.Response, err error) bool {
	if err != nil {
		return true
	}
	return resp != nil && (resp.StatusCode == http.StatusBadGateway ||
		resp.StatusCode == http.StatusServiceUnavailable ||
		resp.StatusCode == http.StatusGatewayTimeout)
}

func (er *EdgeRouter) healthyReserve(failedHost string) string {
	if value := er.healthyHosts.Load(); value != nil {
		for _, host := range value.([]string) {
			if host != "" && host != failedHost {
				return host
			}
		}
	}
	return er.baseHost
}

func (er *EdgeRouter) requestForHost(req *http.Request, host string, body []byte, hasBody bool) *http.Request {
	cloned := req.Clone(req.Context())
	cloned.URL.Scheme = er.scheme
	cloned.URL.Host = host
	cloned.Host = host
	if hasBody {
		cloned.Body = io.NopCloser(bytes.NewReader(body))
		cloned.ContentLength = int64(len(body))
		cloned.GetBody = func() (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(body)), nil
		}
	}
	return cloned
}

func (er *EdgeRouter) backgroundLoop(interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			er.probeAndSelect()
		case <-er.stopCh:
			return
		}
	}
}

type probeResult struct {
	host     string
	rtt      time.Duration
	alive    bool
	edgeNode string
}

func (er *EdgeRouter) probeAndSelect() {
	if !er.probeMu.TryLock() {
		return
	}
	defer er.probeMu.Unlock()

	results := make([]probeResult, len(er.candidates))
	var wg sync.WaitGroup

	// Параллельно опрашиваем все api1..apiN
	for i, host := range er.candidates {
		wg.Add(1)
		go func(idx int, targetHost string) {
			defer wg.Done()
			pingURL := fmt.Sprintf("%s://%s/ping", er.scheme, targetHost)

			start := time.Now()
			resp, err := er.pingClient.Get(pingURL)
			rtt := time.Since(start)

			if err != nil {
				return
			}
			// Вычитываем тело до конца перед закрытием, чтобы Go гарантированно сохранил keep-alive соединение
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()

			// Наш gateway на /ping возвращает 204 No Content (или 200 OK)
			if resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusOK {
				results[idx] = probeResult{
					host:     targetHost,
					rtt:      rtt,
					alive:    true,
					edgeNode: resp.Header.Get("X-Edge-Node"),
				}
			}
		}(i, host)
	}

	wg.Wait()

	currentHost := er.GetActiveHost()
	currentAlive := false
	var currentNewRTT time.Duration

	var bestCandidate *probeResult
	healthy := make([]string, 0, len(results))

	for i := range results {
		res := &results[i]
		if !res.alive {
			continue
		}
		healthy = append(healthy, res.host)
		if res.host == currentHost {
			currentAlive = true
			currentNewRTT = res.rtt
		}
		if bestCandidate == nil || res.rtt < bestCandidate.rtt {
			bestCandidate = res
		}
	}
	er.healthyHosts.Store(healthy)

	// Если ни один из api1..apiN не ответил — откатываемся на базовый хост
	if bestCandidate == nil {
		if currentHost != er.baseHost {
			fmt.Printf(" [⚠️ EDGE ROUTER] Все узлы api1..api%d недоступны! Переключение на фолбэк: %s\n", len(er.candidates), er.baseHost)
			er.activeHost.Store(er.baseHost)
			er.activeRTT.Store(int64(10 * time.Second))
		}
		return
	}

	// Если текущий узел умер или мы сейчас на фолбэке — переключаемся немедленно
	if !currentAlive || currentHost == er.baseHost {
		er.switchNode(bestCandidate)
		return
	}

	// Обновляем актуальный RTT текущего живого узла
	er.activeRTT.Store(int64(currentNewRTT))

	// Гистерезис: переключаемся на другой живой узел только если он быстрее текущего минимум на 25% И на 15мс
	// (защита от постоянных прыжков при разнице в 1-2 мс)
	if bestCandidate.host != currentHost {
		improvement := currentNewRTT - bestCandidate.rtt
		if improvement > 15*time.Millisecond && float64(bestCandidate.rtt) < float64(currentNewRTT)*0.75 {
			er.switchNode(bestCandidate)
		}
	}
}

func (er *EdgeRouter) switchNode(target *probeResult) {
	nodeInfo := ""
	if target.edgeNode != "" {
		nodeInfo = fmt.Sprintf(" [%s]", target.edgeNode)
	}
	fmt.Printf(" 🌐 [EDGE ROUTER] Активный шлюз: %s%s (пинг: %v)\n",
		target.host, nodeInfo, target.rtt.Round(time.Millisecond))

	er.activeHost.Store(target.host)
	er.activeRTT.Store(int64(target.rtt))
}

// DoRequest выполняет HTTP-запрос через APIClient с индивидуальным таймаутом
func DoRequest(req *http.Request, timeout time.Duration) (*http.Response, error) {
	ctx, cancel := context.WithTimeout(req.Context(), timeout)
	reqWithTimeout := req.WithContext(ctx)

	resp, err := APIClient.Do(reqWithTimeout)
	if err != nil {
		cancel()
		return nil, err
	}

	resp.Body = &cancelOnCloseBody{
		ReadCloser: resp.Body,
		cancel:     cancel,
	}
	return resp, nil
}

type cancelOnCloseBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b *cancelOnCloseBody) Close() error {
	err := b.ReadCloser.Close()
	b.cancel()
	return err
}
