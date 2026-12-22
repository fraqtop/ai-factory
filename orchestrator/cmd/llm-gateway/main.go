// Command llm-gateway — локальный OpenAI-совместимый failover-шлюз.
//
// Принимает запросы с полем model (виртуальные роли: scout, coder, coder-mid,
// coder-heavy, architect, reviewer, fallback), идёт по упорядоченному списку
// целей roles[model] и переключается на следующую цель при 429/402/5xx или
// сетевой ошибке. Если роль не найдена — запрос уходит на default_target
// без подмены model. Только стандартная библиотека Go.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	defaultListen               = "127.0.0.1:8318"
	defaultHeaderTimeoutSec     = 25
	defaultCooldownSec          = 60
	defaultFreeLimitCooldownSec = 1800
	defaultQuotaCooldownSec     = 21600
	defaultErrorCooldownSec     = 15
	maxBufferedBody             = 1 << 20  // 1 MiB — предел буферизации тела ошибки
	maxRequestBody              = 32 << 20 // 32 MiB — предел тела запроса
	streamBufSize               = 32 * 1024
)

// Target — одна цель (апстрим), на которую шлюз может отправить запрос.
type Target struct {
	Name      string `json:"name"`
	BaseURL   string `json:"base_url"`
	Model     string `json:"model,omitempty"` // если задано — подменять model в теле
	APIKey    string `json:"api_key,omitempty"`
	APIKeyEnv string `json:"api_key_env,omitempty"`
	UseProxy  bool   `json:"use_proxy"`
}

// apiKey возвращает ключ: сначала api_key, затем значение переменной из api_key_env.
func (t Target) apiKey() string {
	if t.APIKey != "" {
		return t.APIKey
	}
	if t.APIKeyEnv != "" {
		return os.Getenv(t.APIKeyEnv)
	}
	return ""
}

// Config — конфигурация шлюза.
type Config struct {
	Listen               string              `json:"listen"`
	HeaderTimeoutSec     int                 `json:"header_timeout_sec"`
	DefaultCooldownSec   int                 `json:"default_cooldown_sec"`
	FreeLimitCooldownSec int                 `json:"free_limit_cooldown_sec"`
	QuotaCooldownSec     int                 `json:"quota_cooldown_sec"`
	ErrorCooldownSec     int                 `json:"error_cooldown_sec"`
	ProxyURL             string              `json:"proxy_url"`
	DefaultTarget        Target              `json:"default_target"`
	Roles                map[string][]Target `json:"roles"`
}

func loadConfig(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, err
	}
	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		return Config{}, err
	}
	applyDefaults(&cfg)
	return cfg, nil
}

func applyDefaults(cfg *Config) {
	if cfg.Listen == "" {
		cfg.Listen = defaultListen
	}
	if cfg.HeaderTimeoutSec <= 0 {
		cfg.HeaderTimeoutSec = defaultHeaderTimeoutSec
	}
	if cfg.DefaultCooldownSec <= 0 {
		cfg.DefaultCooldownSec = defaultCooldownSec
	}
	if cfg.FreeLimitCooldownSec <= 0 {
		cfg.FreeLimitCooldownSec = defaultFreeLimitCooldownSec
	}
	if cfg.QuotaCooldownSec <= 0 {
		cfg.QuotaCooldownSec = defaultQuotaCooldownSec
	}
	if cfg.ErrorCooldownSec <= 0 {
		cfg.ErrorCooldownSec = defaultErrorCooldownSec
	}
}

// cooldownStore — политика cooldown в памяти (потокобезопасно).
type cooldownStore struct {
	mu    sync.Mutex
	until map[string]time.Time
}

func newCooldownStore() *cooldownStore {
	return &cooldownStore{until: make(map[string]time.Time)}
}

func (c *cooldownStore) set(key string, d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.until[key] = time.Now().Add(d)
}

func (c *cooldownStore) active(key string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	deadline, ok := c.until[key]
	return ok && time.Now().Before(deadline)
}

// targetKey — ключ cooldown: name|base_url|model.
func targetKey(t Target) string {
	return t.Name + "|" + t.BaseURL + "|" + t.Model
}

// upstreamURL склеивает base_url и путь запроса, не дублируя /v1
// (для base с суффиксом /v1 или /openai: у Gemini OpenAI-compat базой служит
// .../v1beta/openai, и путь /v1/chat/completions даёт .../openai/chat/completions).
func upstreamURL(base, path string) string {
	base = strings.TrimRight(base, "/")
	if (strings.HasSuffix(base, "/v1") || strings.HasSuffix(base, "/openai")) &&
		(path == "/v1" || strings.HasPrefix(path, "/v1/")) {
		path = strings.TrimPrefix(path, "/v1")
	}
	return base + path
}

// parseRetryAfter разбирает заголовок Retry-After: секунды или HTTP-дата.
func parseRetryAfter(v string) (time.Duration, bool) {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0, false
	}
	if secs, err := strconv.Atoi(v); err == nil {
		if secs < 0 {
			return 0, false
		}
		return time.Duration(secs) * time.Second, true
	}
	if t, err := http.ParseTime(v); err == nil {
		d := time.Until(t)
		if d < 0 {
			d = 0
		}
		return d, true
	}
	return 0, false
}

// extractModel достаёт строковое поле model из JSON-тела.
func extractModel(body []byte) string {
	var m struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(body, &m); err != nil {
		return ""
	}
	return m.Model
}

type gateway struct {
	cfg      Config
	cooldown *cooldownStore
	direct   *http.Client
	proxy    *http.Client
}

// newGateway создаёт шлюз. Отдельные http.Client для direct и proxy:
// direct всегда с Proxy: nil (игнорирует HTTP_PROXY/HTTPS_PROXY окружения),
// timeout задаётся только через ResponseHeaderTimeout, чтобы не обрывать SSE.
func newGateway(cfg Config) (*gateway, error) {
	headerTimeout := time.Duration(cfg.HeaderTimeoutSec) * time.Second
	directTransport := &http.Transport{Proxy: nil, ResponseHeaderTimeout: headerTimeout}
	var proxyTransport http.RoundTripper = directTransport
	if cfg.ProxyURL != "" {
		u, err := url.Parse(cfg.ProxyURL)
		if err != nil {
			return nil, fmt.Errorf("parse proxy_url: %w", err)
		}
		proxyTransport = &http.Transport{Proxy: http.ProxyURL(u), ResponseHeaderTimeout: headerTimeout}
	}
	return &gateway{
		cfg:      cfg,
		cooldown: newCooldownStore(),
		direct:   &http.Client{Transport: directTransport},
		proxy:    &http.Client{Transport: proxyTransport},
	}, nil
}

func (g *gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet && r.URL.Path == "/healthz" {
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, "ok\n")
		return
	}

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBody))
	if err != nil {
		http.Error(w, `{"error":"read request body"}`, http.StatusBadRequest)
		return
	}
	model := extractModel(body)

	targets := g.cfg.Roles[model]
	substitute := true
	if len(targets) == 0 {
		targets = []Target{g.cfg.DefaultTarget}
		substitute = false
	}

	// Сначала цели без активного cooldown, затем (если все в cooldown)
	// оставшиеся в исходном порядке.
	ordered := make([]Target, 0, len(targets))
	for _, t := range targets {
		if !g.cooldown.active(targetKey(t)) {
			ordered = append(ordered, t)
		}
	}
	for _, t := range targets {
		if g.cooldown.active(targetKey(t)) {
			ordered = append(ordered, t)
		}
	}

	var lastStatus int
	var lastBody []byte
	for _, t := range ordered {
		outBody, sentModel := prepareBody(body, model, t, substitute)
		resp, err := g.forward(r, t, outBody)
		if err != nil {
			if r.Context().Err() != nil {
				return // клиент сам отменил контекст — cooldown не ставим
			}
			g.cooldown.set(targetKey(t), time.Duration(g.cfg.ErrorCooldownSec)*time.Second)
			lastStatus = http.StatusBadGateway
			msg := fmt.Sprintf("upstream %s unreachable: %v", t.Name, err)
			lastBody, _ = json.Marshal(map[string]string{"error": msg})
			continue
		}

		switch {
		case resp.StatusCode == http.StatusTooManyRequests:
			buf, _ := io.ReadAll(io.LimitReader(resp.Body, maxBufferedBody))
			resp.Body.Close()
			cooldown := time.Duration(g.cfg.DefaultCooldownSec) * time.Second
			if bytes.Contains(buf, []byte("FreeUsageLimitError")) {
				cooldown = time.Duration(g.cfg.FreeLimitCooldownSec) * time.Second
			} else if d, ok := parseRetryAfter(resp.Header.Get("Retry-After")); ok {
				cooldown = d
			}
			g.cooldown.set(targetKey(t), cooldown)
			lastStatus, lastBody = resp.StatusCode, buf
			continue
		case resp.StatusCode == http.StatusPaymentRequired:
			buf, _ := io.ReadAll(io.LimitReader(resp.Body, maxBufferedBody))
			resp.Body.Close()
			g.cooldown.set(targetKey(t), time.Duration(g.cfg.QuotaCooldownSec)*time.Second)
			lastStatus, lastBody = resp.StatusCode, buf
			continue
		case resp.StatusCode >= 500:
			buf, _ := io.ReadAll(io.LimitReader(resp.Body, maxBufferedBody))
			resp.Body.Close()
			g.cooldown.set(targetKey(t), time.Duration(g.cfg.ErrorCooldownSec)*time.Second)
			lastStatus, lastBody = resp.StatusCode, buf
			continue
		}

		// 2xx и другие неретраибельные статусы (400/401/404) — стримим напрямую.
		streamResponse(w, resp, t.Name, sentModel)
		return
	}

	if lastStatus == 0 {
		lastStatus = http.StatusBadGateway
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(lastStatus)
	w.Write(lastBody)
}

// prepareBody подменяет model в JSON-теле, если у цели задан model.
// Остальные поля сохраняются байт-в-байт (map[string]json.RawMessage).
func prepareBody(body []byte, model string, t Target, substitute bool) ([]byte, string) {
	if !substitute || t.Model == "" || model == "" {
		return body, model
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(body, &m); err != nil {
		return body, model
	}
	raw, err := json.Marshal(t.Model)
	if err != nil {
		return body, model
	}
	m["model"] = raw
	out, err := json.Marshal(m)
	if err != nil {
		return body, model
	}
	return out, t.Model
}

func (g *gateway) forward(r *http.Request, t Target, body []byte) (*http.Response, error) {
	client := g.direct
	if t.UseProxy && g.proxy != nil {
		client = g.proxy
	}
	reqURL := upstreamURL(t.BaseURL, r.URL.Path)
	if r.URL.RawQuery != "" {
		reqURL += "?" + r.URL.RawQuery
	}
	req, err := http.NewRequestWithContext(r.Context(), r.Method, reqURL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if key := t.apiKey(); key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	return client.Do(req)
}

// hopHeaders — заголовки перехода (hop-by-hop), которые не копируются
// в ответ клиенту при стриминге.
var hopHeaders = map[string]bool{
	"Connection":        true,
	"Transfer-Encoding": true,
	"Keep-Alive":        true,
}

// streamResponse копирует заголовки апстрима, выставляет X-Gateway-* и
// стримит тело через http.Flusher (SSE-безопасно).
func streamResponse(w http.ResponseWriter, resp *http.Response, upstreamName, sentModel string) {
	defer resp.Body.Close()
	for k, vs := range resp.Header {
		if hopHeaders[k] {
			continue
		}
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	w.Header().Set("X-Gateway-Upstream", upstreamName)
	w.Header().Set("X-Gateway-Model", sentModel)
	w.WriteHeader(resp.StatusCode)
	flusher, _ := w.(http.Flusher)
	buf := make([]byte, streamBufSize)
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if err != nil {
			return
		}
	}
}

func main() {
	configPath := flag.String("config", "/etc/llm-gateway/config.json", "path to config JSON")
	flag.Parse()

	cfg, err := loadConfig(*configPath)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	gw, err := newGateway(cfg)
	if err != nil {
		log.Fatalf("init gateway: %v", err)
	}
	if cfg.ProxyURL == "" {
		log.Printf("warning: proxy_url is empty — targets with use_proxy=true will go direct")
	}

	srv := &http.Server{Addr: cfg.Listen, Handler: gw}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	go func() {
		log.Printf("llm-gateway listening on %s", cfg.Listen)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("serve: %v", err)
		}
	}()

	<-ctx.Done()
	log.Printf("shutdown signal received")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Printf("graceful shutdown failed: %v", err)
	}
}
