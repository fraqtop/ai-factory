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
	"cmp"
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
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	defaultListen           = "127.0.0.1:8318"
	defaultHeaderTimeoutSec = 25
	// defaultLocalHeaderTimeoutSec — нижняя граница ResponseHeaderTimeout для
	// direct-транспорта (локальные цели): холодная загрузка модели на llama-swap/
	// omlx может занимать десятки секунд, облачные цели идут через proxy со своим
	// значением header_timeout_sec.
	defaultLocalHeaderTimeoutSec = 90
	defaultCooldownSec           = 60
	defaultFreeLimitCooldownSec  = 1800
	defaultQuotaCooldownSec      = 21600
	defaultErrorCooldownSec      = 15
	defaultMaxErrorCooldownSec   = 300
	defaultCloudMinIntervalMs    = 4100     // чуть больше 4с — не быстрее 14 запросов в минуту на облачную цель
	maxBufferedBody              = 1 << 20  // 1 MiB — предел буферизации тела ошибки
	maxRequestBody               = 32 << 20 // 32 MiB — предел тела запроса
	maxErrorSnippetRunes         = 200
	streamBufSize                = 32 * 1024

	// geminiSkipThoughtSignature — заглушка подписи мысли для Gemini: API
	// принимает её на tool_calls без реальной подписи (вызовы, пришедшие от
	// не-Gemini модели посреди сессии).
	geminiSkipThoughtSignature = "skip_thought_signature_validator"
)

// Target — одна цель (апстрим), на которую шлюз может отправить запрос.
type Target struct {
	Name      string `json:"name"`
	BaseURL   string `json:"base_url"`
	Model     string `json:"model,omitempty"` // если задано — подменять model в теле
	APIKey    string `json:"api_key,omitempty"`
	APIKeyEnv string `json:"api_key_env,omitempty"`
	UseProxy  bool   `json:"use_proxy"`
	// MinIntervalMs — точечное переопределение минимального интервала между
	// запросами к цели (0 — не задано: для облачных целей действует
	// cfg.CloudMinIntervalMs, для локальных пауза не применяется).
	MinIntervalMs int `json:"min_interval_ms,omitempty"`
	// MaxBodyBytes — потолок размера подготовленного JSON-тела в байтах.
	// Если тело больше — цель пропускается без сетевого вызова и без
	// cooldown (например, бесплатный тариф Groq с потолком 8000 TPM:
	// раздутая история ловит HTTP 413 и блокирует цель на 60 с).
	MaxBodyBytes int `json:"max_body_bytes,omitempty"`
	// MaxCompletionTokensCap — потолок max_completion_tokens/max_tokens в теле
	// запроса: превышение урезается до cap до отправки (например, Groq-цель
	// qwen/qwen3.8-27b отклоняет max_completion_tokens > 16384 с HTTP 400 и
	// уходит в cooldown). 0 — не задано, значения не трогаются.
	MaxCompletionTokensCap int `json:"max_completion_tokens_cap,omitempty"`
}

// UnmarshalJSON допускает два формата элемента roles/default_target:
// строку-ссылку на цель из секции targets (по имени; разворачивает
// resolveRoles) и inline-объект прежнего формата Target.
func (t *Target) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if bytes.Equal(trimmed, []byte("null")) {
		return errors.New("target cannot be null")
	}
	if len(trimmed) > 0 && trimmed[0] == '"' {
		var name string
		if err := json.Unmarshal(trimmed, &name); err != nil {
			return fmt.Errorf("target reference: %w", err)
		}
		*t = Target{Name: name}
		return nil
	}
	type plainTarget Target // без рекурсии через UnmarshalJSON
	var pt plainTarget
	if err := json.Unmarshal(trimmed, &pt); err != nil {
		return err
	}
	*t = Target(pt)
	return nil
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
	MaxErrorCooldownSec  int                 `json:"max_error_cooldown_sec"`
	CloudMinIntervalMs   int                 `json:"cloud_min_interval_ms"`
	ProxyURL             string              `json:"proxy_url"`
	Targets              map[string]Target   `json:"targets,omitempty"`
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
	if err := resolveRoles(&cfg); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// resolveRoles заполняет Name цели из ключа карты targets (если поле name не
// задано) и разворачивает строковые ссылки в конкретные Target. Неизвестное
// имя — явная ошибка с именем роли/секции (fail-fast на старте), а не
// молчаливый пропуск. Цели с непустым base_url (старый inline-формат)
// проходят без изменений.
func resolveRoles(cfg *Config) error {
	for name, t := range cfg.Targets {
		if t.Name == "" {
			t.Name = name
			cfg.Targets[name] = t
		}
	}
	resolve := func(t Target, where string) (Target, error) {
		if t.BaseURL != "" || t.Name == "" {
			return t, nil
		}
		ref, ok := cfg.Targets[t.Name]
		if !ok {
			return Target{}, fmt.Errorf("%s: unknown target %q", where, t.Name)
		}
		return ref, nil
	}
	for role, targets := range cfg.Roles {
		for i, t := range targets {
			if t.BaseURL == "" && t.Name == "" {
				return fmt.Errorf("role %s: target has neither base_url nor name", strconv.Quote(role))
			}
			rt, err := resolve(t, "role "+strconv.Quote(role))
			if err != nil {
				return err
			}
			targets[i] = rt
		}
	}
	dt, err := resolve(cfg.DefaultTarget, "default_target")
	if err != nil {
		return err
	}
	cfg.DefaultTarget = dt
	return nil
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
	if cfg.MaxErrorCooldownSec <= 0 {
		cfg.MaxErrorCooldownSec = defaultMaxErrorCooldownSec
	}
	// 0 — не задано: выставляем дефолт; отрицательное значение (например -1)
	// отключает ожидание между облачными запросами (быстрые тесты).
	if cfg.CloudMinIntervalMs == 0 {
		cfg.CloudMinIntervalMs = defaultCloudMinIntervalMs
	}
}

// cooldownStore — политика cooldown в памяти (потокобезопасно).
type cooldownStore struct {
	mu     sync.Mutex
	until  map[string]time.Time
	streak map[string]int
}

func newCooldownStore() *cooldownStore {
	return &cooldownStore{until: make(map[string]time.Time), streak: make(map[string]int)}
}

func (c *cooldownStore) set(key string, d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	// Любой полученный HTTP-статус (429/402/404/410/5xx) сбрасывает серию
	// сетевых таймаутов — backoff накоплен только для err != nil.
	delete(c.streak, key)
	c.until[key] = time.Now().Add(d)
}

// setError увеличивает счётчик подряд идущих сетевых ошибок/таймаутов цели
// и выставляет cooldown base * 4^(streak-1), ограниченный maxCooldown.
func (c *cooldownStore) setError(key string, base, maxCooldown time.Duration) time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.streak[key]++
	d := base
	for i := 1; i < c.streak[key] && d < maxCooldown; i++ {
		d *= 4
	}
	if d > maxCooldown {
		d = maxCooldown
	}
	c.until[key] = time.Now().Add(d)
	return d
}

// reset сбрасывает серию ошибок после успешного ответа цели.
func (c *cooldownStore) reset(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.streak, key)
}

func (c *cooldownStore) active(key string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	deadline, ok := c.until[key]
	if !ok {
		return false
	}
	if time.Now().Before(deadline) {
		return true
	}
	// Истёкшие записи удаляем, чтобы map не росла вечно; серию ошибок
	// (streak) не трогаем — её сбрасывает только успешный ответ.
	delete(c.until, key)
	if c.streak[key] == 0 {
		delete(c.streak, key)
	}
	return false
}

// rateLimiter — потокобезопасный ограничитель темпа запросов по ключу цели
// (ключ общий для всех ролей, ссылающихся на одну цель).
type rateLimiter struct {
	mu          sync.Mutex
	nextAllowed map[string]time.Time
}

func newRateLimiter() *rateLimiter {
	return &rateLimiter{nextAllowed: make(map[string]time.Time)}
}

// wait резервирует следующий слот для key (max(now, nextAllowed[key])) и
// сдвигает его на interval; мьютекс освобождается до ожидания, чтобы не
// блокировать другие цели. interval <= 0 — сразу nil. При отмене контекста
// останавливает таймер и возвращает ctx.Err().
func (rl *rateLimiter) wait(ctx context.Context, key string, interval time.Duration) error {
	if interval <= 0 {
		return nil
	}
	rl.mu.Lock()
	slot := time.Now()
	next, ok := rl.nextAllowed[key]
	if ok && next.After(slot) {
		slot = next
	} else {
		// Слот уже в прошлом (или записи нет) — удаляем, чтобы map не росла
		// вечно для целей, к которым запросы больше не идут.
		delete(rl.nextAllowed, key)
	}
	rl.nextAllowed[key] = slot.Add(interval)
	rl.mu.Unlock()

	waitDur := time.Until(slot)
	if waitDur <= 0 {
		return nil
	}
	timer := time.NewTimer(waitDur)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// targetInterval возвращает минимальный интервал между запросами к цели t:
// явный t.MinIntervalMs, иначе для облачных целей (use_proxy: true) —
// cfg.CloudMinIntervalMs; локальные цели без явного интервала не замедляются.
func (g *gateway) targetInterval(t Target) time.Duration {
	ms := t.MinIntervalMs
	if ms == 0 && t.UseProxy {
		ms = g.cfg.CloudMinIntervalMs
	}
	return time.Duration(ms) * time.Millisecond
}

// targetKey — ключ cooldown: name|base_url|model.
func targetKey(t Target) string {
	return t.Name + "|" + t.BaseURL + "|" + t.Model
}

// apiVersionBase — суффиксы баз, после которых /v1 из клиентского пути
// избыточен: /openai (Gemini OpenAI-compat) и версионные API-базы вида /v4
// (z.ai: .../api/paas/v4 + /chat/completions).
var apiVersionBase = regexp.MustCompile(`/v\d+$|/openai$`)

// upstreamURL склеивает base_url и путь запроса, не дублируя /v1
// (для base с суффиксом /vN или /openai: у Gemini OpenAI-compat базой служит
// .../v1beta/openai, и путь /v1/chat/completions даёт .../openai/chat/completions).
func upstreamURL(base, path string) string {
	base = strings.TrimRight(base, "/")
	if apiVersionBase.MatchString(base) &&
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

// targetModelKey — ключ метрик модели: (имя цели, модель).
type targetModelKey struct {
	target string
	model  string
}

// modelMetrics — потокобезопасное хранилище метрик времени обработки
// запросов по целям и моделям в памяти.
type modelMetrics struct {
	mu       sync.Mutex
	seconds  map[targetModelKey]float64
	requests map[targetModelKey]uint64
}

func newModelMetrics() *modelMetrics {
	return &modelMetrics{
		seconds:  make(map[targetModelKey]float64),
		requests: make(map[targetModelKey]uint64),
	}
}

// init предварительно инициализирует нулевые записи для всех целей из
// cfg.Targets, чтобы модели присутствовали в /metrics до первого запроса.
func (m *modelMetrics) init(targets map[string]Target) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, t := range targets {
		k := targetModelKey{target: t.Name, model: t.Model}
		if _, ok := m.seconds[k]; !ok {
			m.seconds[k] = 0
			m.requests[k] = 0
		}
	}
}

// record добавляет длительность одной попытки к метрикам цели.
func (m *modelMetrics) record(target, model string, d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := targetModelKey{target: target, model: model}
	m.seconds[k] += d.Seconds()
	m.requests[k]++
}

// metricRow — снимок одной серии для вывода в /metrics.
type metricRow struct {
	key      targetModelKey
	seconds  float64
	requests uint64
}

// rows возвращает копию всех серий, отсортированную по (target, model).
func (m *modelMetrics) rows() []metricRow {
	m.mu.Lock()
	defer m.mu.Unlock()
	rows := make([]metricRow, 0, len(m.seconds))
	for k, s := range m.seconds {
		rows = append(rows, metricRow{key: k, seconds: s, requests: m.requests[k]})
	}
	slices.SortFunc(rows, func(a, b metricRow) int {
		return cmp.Or(strings.Compare(a.key.target, b.key.target), strings.Compare(a.key.model, b.key.model))
	})
	return rows
}

// activeCall — одна in-flight попытка обработки запроса на цели.
type activeCall struct {
	Role    string `json:"role"`
	Target  string `json:"target"`
	Model   string `json:"model"`
	started time.Time
}

// activeEntry — снимок активного вызова для JSON-вывода GET /active.
type activeEntry struct {
	Role      string `json:"role"`
	Target    string `json:"target"`
	Model     string `json:"model"`
	ElapsedMs int64  `json:"elapsed_ms"`
}

// activeTracker — потокобезопасное хранилище активных (in-flight) попыток.
type activeTracker struct {
	mu     sync.Mutex
	nextID uint64
	calls  map[uint64]activeCall
}

func newActiveTracker() *activeTracker {
	return &activeTracker{calls: make(map[uint64]activeCall)}
}

// begin регистрирует активную попытку под новым ID и возвращает функцию
// завершения, удаляющую запись по ID (идемпотентна: повторный вызов — no-op).
func (a *activeTracker) begin(role, target, model string) func() {
	a.mu.Lock()
	a.nextID++
	id := a.nextID
	a.calls[id] = activeCall{Role: role, Target: target, Model: model, started: time.Now()}
	a.mu.Unlock()
	return func() {
		a.mu.Lock()
		delete(a.calls, id)
		a.mu.Unlock()
	}
}

// snapshot возвращает активные вызовы, отсортированные по возрастанию ID
// (порядку старта); при отсутствии активных вызовов — не-nil пустой срез.
func (a *activeTracker) snapshot() []activeEntry {
	a.mu.Lock()
	defer a.mu.Unlock()
	ids := make([]uint64, 0, len(a.calls))
	for id := range a.calls {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	out := make([]activeEntry, 0, len(ids))
	for _, id := range ids {
		c := a.calls[id]
		out = append(out, activeEntry{
			Role:      c.Role,
			Target:    c.Target,
			Model:     c.Model,
			ElapsedMs: time.Since(c.started).Milliseconds(),
		})
	}
	return out
}

type gateway struct {
	cfg      Config
	cooldown *cooldownStore
	limiter  *rateLimiter
	metrics  *modelMetrics
	active   *activeTracker
	direct   *http.Client
	proxy    *http.Client
}

// newGateway создаёт шлюз. Отдельные http.Client для direct и proxy:
// direct всегда с Proxy: nil (игнорирует HTTP_PROXY/HTTPS_PROXY окружения).
// Транспорты клонируются из http.DefaultTransport, сохраняя DialContext,
// TLSHandshakeTimeout и IdleConnTimeout (иначе зависание TCP/TLS ждало бы
// системного таймаута ядра); поверх выставляется только Proxy и
// ResponseHeaderTimeout, чтобы не обрывать SSE. Direct получает щедрый
// таймаут заголовков (не меньше defaultLocalHeaderTimeoutSec): локальные цели
// могут холодно грузить модель десятки секунд; proxy-целям (облако) остаётся
// настроенный header_timeout_sec.
func newGateway(cfg Config) (*gateway, error) {
	headerTimeout := time.Duration(cfg.HeaderTimeoutSec) * time.Second
	directTransport := http.DefaultTransport.(*http.Transport).Clone()
	directTransport.Proxy = nil
	directTransport.ResponseHeaderTimeout = max(headerTimeout, time.Duration(defaultLocalHeaderTimeoutSec)*time.Second)
	proxyTransport := directTransport
	if cfg.ProxyURL != "" {
		u, err := url.Parse(cfg.ProxyURL)
		if err != nil {
			return nil, fmt.Errorf("parse proxy_url: %w", err)
		}
		pt := directTransport.Clone()
		pt.Proxy = http.ProxyURL(u)
		pt.ResponseHeaderTimeout = headerTimeout
		proxyTransport = pt
	}
	metrics := newModelMetrics()
	metrics.init(cfg.Targets)
	return &gateway{
		cfg:      cfg,
		cooldown: newCooldownStore(),
		limiter:  newRateLimiter(),
		metrics:  metrics,
		active:   newActiveTracker(),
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

	if r.Method == http.MethodGet && (r.URL.Path == "/v1/models" || r.URL.Path == "/models") {
		g.handleModels(w)
		return
	}

	if r.Method == http.MethodGet && r.URL.Path == "/metrics" {
		g.handleMetrics(w)
		return
	}

	if r.Method == http.MethodGet && r.URL.Path == "/active" {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(g.active.snapshot())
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
		handled, status, errBody := g.tryTarget(w, r, model, t, body, substitute)
		if handled {
			return
		}
		lastStatus, lastBody = status, errBody
	}

	if lastStatus == 0 {
		lastStatus = http.StatusBadGateway
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(lastStatus)
	w.Write(lastBody)
}

// tryTarget выполняет одну попытку обработки запроса на цели t. Возвращает
// handled=true, когда запрос полностью обработан (ответ стримнут клиенту или
// клиент отменил контекст), иначе — status и errBody для запоминания
// последней неудачи (переход к следующей цели).
func (g *gateway) tryTarget(w http.ResponseWriter, r *http.Request, model string, t Target, body []byte, substitute bool) (handled bool, status int, errBody []byte) {
	outBody, sentModel := prepareBody(body, model, t, substitute)
	// Тяжёлый запрос для цели с потолком тела — пропуск без сетевого вызова,
	// до active.begin/limiter.wait/forward/cooldown.set/metrics.record: цель
	// не тратит паузу темпа и остаётся доступной для следующего компактного
	// запроса.
	if t.MaxBodyBytes > 0 && len(outBody) > t.MaxBodyBytes {
		log.Printf("skip role=%s target=%s model=%s status=413 cooldown=0s ms=0",
			model, t.Name, sentModel)
		return false, http.StatusRequestEntityTooLarge, []byte(`{"error":"request body exceeds target max_body_bytes"}`)
	}
	start := time.Now()
	done := g.active.begin(model, t.Name, sentModel)
	defer done()
	// Ожидание темпа для облачных целей — после active.begin, чтобы ожидание
	// было видно в GET /active. Отмена клиента — без cooldown и метрики.
	if err := g.limiter.wait(r.Context(), targetKey(t), g.targetInterval(t)); err != nil {
		return true, 0, nil
	}
	resp, err := g.forward(r, t, outBody)
	ms := time.Since(start).Milliseconds()
	if err != nil {
		if r.Context().Err() != nil {
			return true, 0, nil // клиент сам отменил контекст — cooldown не ставим, метрику не пишем
		}
		g.metrics.record(t.Name, t.Model, time.Since(start))
		cooldown := g.cooldown.setError(targetKey(t),
			time.Duration(g.cfg.ErrorCooldownSec)*time.Second,
			time.Duration(g.cfg.MaxErrorCooldownSec)*time.Second)
		log.Printf("skip role=%s target=%s model=%s status=0 cooldown=%s ms=%d err=%q",
			model, t.Name, sentModel, cooldown, ms, err.Error())
		msg := fmt.Sprintf("upstream %s unreachable: %v", t.Name, err)
		errBody, _ = json.Marshal(map[string]string{"error": msg})
		return false, http.StatusBadGateway, errBody
	}

	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		buf, _ := io.ReadAll(io.LimitReader(resp.Body, maxBufferedBody))
		resp.Body.Close()
		g.metrics.record(t.Name, t.Model, time.Since(start))
		cooldown := time.Duration(g.cfg.DefaultCooldownSec) * time.Second
		if bytes.Contains(buf, []byte("FreeUsageLimitError")) {
			cooldown = time.Duration(g.cfg.FreeLimitCooldownSec) * time.Second
		} else if bytes.Contains(buf, []byte("requests per day")) || bytes.Contains(buf, []byte("PerDay")) {
			// Дневная квота исчерпана (например, Gemini "requests per day"):
			// долгий quota cooldown вместо минутного повтора каждую минуту.
			cooldown = time.Duration(g.cfg.QuotaCooldownSec) * time.Second
		} else if d, ok := parseRetryAfter(resp.Header.Get("Retry-After")); ok {
			cooldown = d
		}
		g.cooldown.set(targetKey(t), cooldown)
		log.Printf("skip role=%s target=%s model=%s status=%d cooldown=%s ms=%d err=%q",
			model, t.Name, sentModel, resp.StatusCode, cooldown, ms, compactErrorSnippet(buf))
		return false, resp.StatusCode, buf
	case resp.StatusCode == http.StatusPaymentRequired:
		buf, _ := io.ReadAll(io.LimitReader(resp.Body, maxBufferedBody))
		resp.Body.Close()
		g.metrics.record(t.Name, t.Model, time.Since(start))
		cooldown := time.Duration(g.cfg.QuotaCooldownSec) * time.Second
		g.cooldown.set(targetKey(t), cooldown)
		log.Printf("skip role=%s target=%s model=%s status=%d cooldown=%s ms=%d",
			model, t.Name, sentModel, resp.StatusCode, cooldown, ms)
		return false, resp.StatusCode, buf
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		// Отозванный ключ (401) или блок IP выходного узла подписки (403):
		// failover на следующую цель. Для 403 — короткий cooldown, чтобы
		// временный блок IP перепроверялся быстрее.
		buf, _ := io.ReadAll(io.LimitReader(resp.Body, maxBufferedBody))
		resp.Body.Close()
		g.metrics.record(t.Name, t.Model, time.Since(start))
		cooldown := time.Duration(g.cfg.QuotaCooldownSec) * time.Second
		if resp.StatusCode == http.StatusForbidden {
			cooldown = time.Duration(g.cfg.DefaultCooldownSec) * time.Second
		}
		g.cooldown.set(targetKey(t), cooldown)
		log.Printf("skip role=%s target=%s model=%s status=%d cooldown=%s ms=%d",
			model, t.Name, sentModel, resp.StatusCode, cooldown, ms)
		return false, resp.StatusCode, buf
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone:
		// Модель удалена/выведена из эксплуатации — quota cooldown и
		// переход к следующей цели вместо обрыва запроса.
		buf, _ := io.ReadAll(io.LimitReader(resp.Body, maxBufferedBody))
		resp.Body.Close()
		g.metrics.record(t.Name, t.Model, time.Since(start))
		cooldown := time.Duration(g.cfg.QuotaCooldownSec) * time.Second
		g.cooldown.set(targetKey(t), cooldown)
		log.Printf("dead role=%s target=%s model=%s status=%d cooldown=%s ms=%d",
			model, t.Name, sentModel, resp.StatusCode, cooldown, ms)
		return false, resp.StatusCode, buf
	case resp.StatusCode >= 500:
		buf, _ := io.ReadAll(io.LimitReader(resp.Body, maxBufferedBody))
		resp.Body.Close()
		g.metrics.record(t.Name, t.Model, time.Since(start))
		cooldown := time.Duration(g.cfg.ErrorCooldownSec) * time.Second
		g.cooldown.set(targetKey(t), cooldown)
		log.Printf("skip role=%s target=%s model=%s status=%d cooldown=%s ms=%d",
			model, t.Name, sentModel, resp.StatusCode, cooldown, ms)
		return false, resp.StatusCode, buf
	case resp.StatusCode == http.StatusBadRequest:
		// Смена провайдера посреди сессии: несовместимые поля истории от
		// предыдущего провайдера. Failover на следующую цель с коротким cooldown.
		buf, _ := io.ReadAll(io.LimitReader(resp.Body, maxBufferedBody))
		resp.Body.Close()
		g.metrics.record(t.Name, t.Model, time.Since(start))
		cooldown := time.Duration(g.cfg.DefaultCooldownSec) * time.Second
		g.cooldown.set(targetKey(t), cooldown)
		log.Printf("skip role=%s target=%s model=%s status=%d cooldown=%s ms=%d err=%q",
			model, t.Name, sentModel, resp.StatusCode, cooldown, ms, compactErrorSnippet(buf))
		return false, resp.StatusCode, buf
	case resp.StatusCode == http.StatusRequestEntityTooLarge:
		// Накопленный контекст выше потолка токенов запроса: та же цель
		// останется слишком маленькой и для следующего запроса сессии,
		// cooldown не нужен — failover сразу, серия ошибок не трогается.
		buf, _ := io.ReadAll(io.LimitReader(resp.Body, maxBufferedBody))
		resp.Body.Close()
		g.metrics.record(t.Name, t.Model, time.Since(start))
		log.Printf("skip role=%s target=%s model=%s status=%d cooldown=0s ms=%d err=%q",
			model, t.Name, sentModel, resp.StatusCode, ms, compactErrorSnippet(buf))
		return false, resp.StatusCode, buf
	}

	// 2xx и прочие неретраибельные статусы вне веток switch — стримим напрямую.
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		log.Printf("route role=%s target=%s model=%s status=%d ms=%d",
			model, t.Name, sentModel, resp.StatusCode, ms)
	} else {
		log.Printf("fail role=%s target=%s model=%s status=%d ms=%d",
			model, t.Name, sentModel, resp.StatusCode, ms)
	}
	g.cooldown.reset(targetKey(t))
	streamResponse(w, resp, t.Name, sentModel)
	// Засчитываем полное время попытки вместе со стримингом тела
	// (для SSE — вся генерация ответа, а не только заголовки).
	g.metrics.record(t.Name, t.Model, time.Since(start))
	return true, 0, nil
}

type modelEntry struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	OwnedBy string `json:"owned_by"`
}

// handleModels возвращает отсортированный список виртуальных ролей из cfg.Roles
// в OpenAI-совместимом формате, не обращаясь к внешним и локальным апстримам.
func (g *gateway) handleModels(w http.ResponseWriter) {
	roles := make([]string, 0, len(g.cfg.Roles))
	for role := range g.cfg.Roles {
		if role != "" {
			roles = append(roles, role)
		}
	}
	slices.Sort(roles)

	data := make([]modelEntry, 0, len(roles))
	for _, role := range roles {
		data = append(data, modelEntry{
			ID:      role,
			Object:  "model",
			OwnedBy: "llm-gateway",
		})
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(struct {
		Object string       `json:"object"`
		Data   []modelEntry `json:"data"`
	}{
		Object: "list",
		Data:   data,
	})
}

// escapeLabelValue экранирует обратный слэш, кавычки и перевод строки
// в значениях лейблов Prometheus.
func escapeLabelValue(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	return strings.ReplaceAll(s, "\n", `\n`)
}

// handleMetrics отдаёт метрики времени работы моделей из targets в формате
// Prometheus text 0.0.4 (серии отсортированы по target и model).
func (g *gateway) handleMetrics(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	var b strings.Builder
	b.WriteString("# HELP llm_gateway_request_duration_seconds_sum Total time spent handling requests per target and model.\n")
	b.WriteString("# TYPE llm_gateway_request_duration_seconds_sum counter\n")
	rows := g.metrics.rows()
	for _, row := range rows {
		fmt.Fprintf(&b, "llm_gateway_request_duration_seconds_sum{target=\"%s\",model=\"%s\"} %s\n",
			escapeLabelValue(row.key.target), escapeLabelValue(row.key.model),
			strconv.FormatFloat(row.seconds, 'g', -1, 64))
	}
	b.WriteString("# HELP llm_gateway_requests_total Total request attempts per target and model.\n")
	b.WriteString("# TYPE llm_gateway_requests_total counter\n")
	for _, row := range rows {
		fmt.Fprintf(&b, "llm_gateway_requests_total{target=\"%s\",model=\"%s\"} %d\n",
			escapeLabelValue(row.key.target), escapeLabelValue(row.key.model), row.requests)
	}
	io.WriteString(w, b.String())
}

// compactErrorSnippet сжимает тело ошибки апстрима в одну строку для лога:
// схлопывает переводы строк и обрезает до 200 символов (рун). Тело запроса
// и заголовки (в т.ч. секреты) в лог не попадают — только фрагмент ответа.
func compactErrorSnippet(buf []byte) string {
	s := strings.Join(strings.Fields(string(buf)), " ")
	if r := []rune(s); len(r) > maxErrorSnippetRunes {
		s = string(r[:maxErrorSnippetRunes])
	}
	return s
}

// stripExtraContent удаляет ключ extra_content (thought_signature от Google)
// из каждого элемента массива messages — другие OpenAI-совместимые провайдеры
// (например, Groq) отвергают его с HTTP 400 при переключении посреди сессии.
// Возвращает true, если удалён хотя бы один ключ; если "messages" отсутствует,
// имеет иной формат или ключ не встречался — ничего не меняет.
func stripExtraContent(m map[string]json.RawMessage) bool {
	return stripProviderFields(m, true, false)
}

// stripProviderFields удаляет провайдер-специфичные поля из каждого элемента
// массива messages: extra_content — если stripExtra, reasoning_content и
// reasoning — если stripReasoning. Возвращает true, если удалён хотя бы один
// ключ; если "messages" отсутствует, имеет иной формат или ключи не
// встречались — ничего не меняет.
func stripProviderFields(m map[string]json.RawMessage, stripExtra, stripReasoning bool) bool {
	raw, ok := m["messages"]
	if !ok {
		return false
	}
	var msgs []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &msgs); err != nil {
		return false
	}
	changed := false
	for _, msg := range msgs {
		if stripExtra {
			if _, ok := msg["extra_content"]; ok {
				delete(msg, "extra_content")
				changed = true
			}
		}
		if stripReasoning {
			for _, key := range []string{"reasoning_content", "reasoning"} {
				if _, ok := msg[key]; ok {
					delete(msg, key)
					changed = true
				}
			}
		}
	}
	if !changed {
		return false
	}
	out, err := json.Marshal(msgs)
	if err != nil {
		return false
	}
	m["messages"] = out
	return true
}

// geminiSkipThoughtSignatureExtra — значение extra_content с заглушкой
// thought_signature для Gemini.
var geminiSkipThoughtSignatureExtra = json.RawMessage(`{"google":{"thought_signature":"` + geminiSkipThoughtSignature + `"}}`)

// ensureGeminiThoughtSignatures добавляет заглушку thought_signature в
// extra_content каждому элементу tool_calls, где реальной подписи от Gemini
// ещё нет. Gemini отклоняет историю с вызовами инструментов, пришедшими от
// не-Gemini модели (HTTP 400 Function call is missing a thought_signature).
// Существующие подписи и прочие ключи tool_calls не трогаются. Возвращает
// true, если что-то изменено; если "messages" отсутствует, имеет иной формат
// или всех подписей уже достаточно — ничего не меняет.
func ensureGeminiThoughtSignatures(m map[string]json.RawMessage) bool {
	raw, ok := m["messages"]
	if !ok {
		return false
	}
	var msgs []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &msgs); err != nil {
		return false
	}
	changed := false
	for _, msg := range msgs {
		rawCalls, ok := msg["tool_calls"]
		if !ok {
			continue
		}
		var calls []map[string]json.RawMessage
		if err := json.Unmarshal(rawCalls, &calls); err != nil || len(calls) == 0 {
			continue
		}
		callsChanged := false
		for _, tc := range calls {
			if hasGeminiThoughtSignature(tc["extra_content"]) {
				continue
			}
			tc["extra_content"] = geminiSkipThoughtSignatureExtra
			callsChanged = true
		}
		if !callsChanged {
			continue
		}
		out, err := json.Marshal(calls)
		if err != nil {
			continue
		}
		msg["tool_calls"] = out
		changed = true
	}
	if !changed {
		return false
	}
	out, err := json.Marshal(msgs)
	if err != nil {
		return false
	}
	m["messages"] = out
	return true
}

// hasGeminiThoughtSignature сообщает, содержит ли raw extra_content
// непустую google.thought_signature.
func hasGeminiThoughtSignature(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var extra struct {
		Google struct {
			ThoughtSignature string `json:"thought_signature"`
		} `json:"google"`
	}
	if err := json.Unmarshal(raw, &extra); err != nil {
		return false
	}
	return extra.Google.ThoughtSignature != ""
}

// clampMaxTokens урезает числовые max_completion_tokens и max_tokens в теле до
// capVal, если они больше (например, потолок 16384 у Groq-цели qwen/qwen3.8-27b:
// превышение даёт HTTP 400 и cooldown цели). Значения меньше или равные capVal,
// отсутствующие ключи и нецелочисленные значения (строки, bool, null, float) не
// трогаются. Возвращает true, если что-то изменено; capVal <= 0 — no-op.
func clampMaxTokens(m map[string]json.RawMessage, capVal int) bool {
	if capVal <= 0 {
		return false
	}
	changed := false
	for _, key := range []string{"max_completion_tokens", "max_tokens"} {
		raw, ok := m[key]
		if !ok {
			continue
		}
		var n int
		if err := json.Unmarshal(raw, &n); err != nil {
			continue
		}
		if n > capVal {
			m[key] = json.RawMessage(strconv.Itoa(capVal))
			changed = true
		}
	}
	return changed
}

// prepareBody подменяет model в JSON-теле, если у цели задан model, для
// не-Gemini целей (base_url без generativelanguage.googleapis.com) вырезает
// extra_content из messages — независимо от substitute (в т.ч. при откате на
// default_target), а для Gemini-целей проставляет заглушку thought_signature
// элементам tool_calls без реальной подписи — тоже независимо от substitute.
// Поля reasoning_content и reasoning вырезаются всегда, когда цель задана через
// base_url (свой провайдер или substitute-откат): reasoning-поля одного
// провайдера ломают схему следующего. Если у цели задан
// MaxCompletionTokensCap, max_completion_tokens/max_tokens выше потолка
// урезаются до него. Остальные поля сохраняются байт-в-байт
// (map[string]json.RawMessage); если ничего не изменилось — тело не перекодируется.
func prepareBody(body []byte, model string, t Target, substitute bool) ([]byte, string) {
	isGemini := strings.Contains(t.BaseURL, "generativelanguage.googleapis.com")
	stripExtra := !isGemini
	stripReasoning := substitute || t.BaseURL != ""
	var m map[string]json.RawMessage
	if err := json.Unmarshal(body, &m); err != nil {
		return body, model
	}
	changed := false
	sentModel := model
	if substitute && t.Model != "" && model != "" {
		raw, err := json.Marshal(t.Model)
		if err == nil {
			m["model"] = raw
			sentModel = t.Model
			changed = true
		}
	}
	if stripProviderFields(m, stripExtra, stripReasoning) {
		changed = true
	}
	if isGemini && ensureGeminiThoughtSignatures(m) {
		changed = true
	}
	if clampMaxTokens(m, t.MaxCompletionTokensCap) {
		changed = true
	}
	if !changed {
		return body, model
	}
	out, err := json.Marshal(m)
	if err != nil {
		return body, model
	}
	return out, sentModel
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
