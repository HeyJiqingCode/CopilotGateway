package web

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed static
var staticFS embed.FS

const (
	cookieName          = "copilotgateway_session"
	maxLoginBody        = 4 << 10 // 4 KiB; login payload is just username + password
	loginRateLimitMax   = 10
	loginRateLimitWin   = 5 * time.Minute
	loginLimiterMaxKeys = 4096
)

type loginAttempt struct {
	count   int
	resetAt time.Time
}

// loginLimiter bounds per-client login attempts in memory.
type loginLimiter struct {
	mu       sync.Mutex
	attempts map[string]loginAttempt
	now      func() time.Time
}

func newLoginLimiter() *loginLimiter {
	return &loginLimiter{
		attempts: make(map[string]loginAttempt),
		now:      time.Now,
	}
}

// allow counts a login attempt, or reports how long to wait once the limit is
// reached. It runs before the body is read, so parallel requests cannot get
// past it; a successful login resets the count.
func (l *loginLimiter) allow(key string) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	entry := l.attempts[key]
	if !entry.resetAt.After(now) {
		if len(l.attempts) >= loginLimiterMaxKeys {
			for k, v := range l.attempts {
				if !v.resetAt.After(now) {
					delete(l.attempts, k)
				}
			}
			// Keep memory strictly bounded even under a flood of addresses.
			if len(l.attempts) >= loginLimiterMaxKeys {
				clear(l.attempts)
			}
		}
		entry = loginAttempt{resetAt: now.Add(loginRateLimitWin)}
	}
	if entry.count >= loginRateLimitMax {
		return false, entry.resetAt.Sub(now)
	}
	entry.count++
	l.attempts[key] = entry
	return true, 0
}

func (l *loginLimiter) reset(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.attempts, key)
}

// clientIP returns the address login attempts are counted by. Clients can forge
// X-Forwarded-For, so it is read only behind a trusted proxy, and then only the
// last entry, which that proxy wrote.
func (h *Handler) clientIP(r *http.Request) string {
	if h.cfg.TrustProxy {
		xff := strings.Join(r.Header.Values("X-Forwarded-For"), ",")
		if ip, ok := parseIP(xff[strings.LastIndexByte(xff, ',')+1:]); ok {
			return ip
		}
	}
	if ip, ok := parseIP(r.RemoteAddr); ok {
		return ip
	}
	return r.RemoteAddr
}

// parseIP parses an address with or without a port. IPv6 is reduced to its /64
// network, since one host can usually pick any address inside it.
func parseIP(s string) (string, bool) {
	s = strings.TrimSpace(s)
	addr, err := netip.ParseAddr(s)
	if err != nil {
		addrPort, err := netip.ParseAddrPort(s)
		if err != nil {
			return "", false
		}
		addr = addrPort.Addr()
	}
	addr = addr.Unmap()
	if addr.Is6() {
		return netip.PrefixFrom(addr, 64).Masked().String(), true
	}
	return addr.String(), true
}

// Config 是 web UI 的启用配置(凭据 + 会话时长)。
type Config struct {
	Username     string
	Password     string
	SessionHours int
	// TrustProxy 表示前面有且只有一层可信反代,登录限速按它写入的 X-Forwarded-For 识别客户端。
	TrustProxy bool
	// APIKeys 供页面「接入信息」展示与复制,由 main 注入(与网关鉴权同一份)。
	APIKeys []string
	// Update 报告是否有比当前构建更新的正式版本;nil 表示不检查(由 main 注入)。
	Update func() (Release, bool)
}

// Release 是比当前构建更新的正式版本,页面据此提示升级。
type Release struct {
	Version string `json:"version"` // 新版本 tag,如 v1.3.0
	URL     string `json:"url"`     // 新版本的 GitHub Release 页面
	Current string `json:"current"` // 当前运行的版本
}

// ConfigFromEnv 从环境变量读取配置;用户名或密码缺失时返回 false(web 不启用)。
func ConfigFromEnv() (Config, bool) {
	username := os.Getenv("COPILOTGW_WEB_USERNAME")
	password := os.Getenv("COPILOTGW_WEB_PASSWORD")
	if username == "" || password == "" {
		return Config{}, false
	}
	hours := 24
	if v := os.Getenv("COPILOTGW_WEB_SESSION_HOURS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			hours = n
		}
	}
	trustProxy := false
	if v := os.Getenv("COPILOTGW_WEB_TRUST_PROXY"); v != "" {
		var err error
		if trustProxy, err = strconv.ParseBool(v); err != nil {
			slog.Warn("invalid COPILOTGW_WEB_TRUST_PROXY; X-Forwarded-For stays untrusted", "value", v)
		}
	}
	return Config{Username: username, Password: password, SessionHours: hours, TrustProxy: trustProxy}, true
}

// ModelsSource 是数据端点所需的最小数据源接口(*copilot.Models 满足)。
type ModelsSource interface {
	GetRaw(ctx context.Context) ([]byte, error)
	CachedAt() time.Time
	// Refresh 绕过缓存期限,立即从上游重新拉取。
	Refresh(ctx context.Context) error
}

// Handler 承载 web UI 全部路由:页面、登录会话与数据端点。
type Handler struct {
	cfg          Config
	sessions     *sessionStore
	models       ModelsSource
	loginLimiter *loginLimiter
}

func NewHandler(cfg Config, source ModelsSource) *Handler {
	return &Handler{
		cfg:          cfg,
		sessions:     newSessionStore(),
		models:       source,
		loginLimiter: newLoginLimiter(),
	}
}

// Register 把 web 路由挂到 mux;未调用则所有 web 路径自然 404。
func (h *Handler) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /{$}", h.handleIndex)
	mux.HandleFunc("GET /login", h.handleLoginPage)
	mux.HandleFunc("POST /auth/login", h.handleLogin)
	mux.HandleFunc("POST /auth/logout", h.handleLogout)
	mux.HandleFunc("GET /web/api/models", h.handleModels)
	mux.HandleFunc("POST /web/api/models/refresh", h.handleModelsRefresh)
	mux.HandleFunc("GET /web/api/config", h.handleConfig)
	mux.HandleFunc("GET /web/assets/{file}", handleAsset)
}

// assetTypes 是登录页和目录页共用的静态资源白名单;登录前也要能加载。
var assetTypes = map[string]string{
	"app.css":              "text/css; charset=utf-8",
	"app.js":               "text/javascript; charset=utf-8",
	"icons.svg":            "image/svg+xml",
	"favicon.svg":          "image/svg+xml",
	"favicon-32.png":       "image/png",
	"apple-touch-icon.png": "image/png",
}

type embeddedAsset struct {
	contentType string
	data        []byte
	etag        string
}

var preloadedAssets = loadEmbeddedAssets()

func loadEmbeddedAssets() map[string]embeddedAsset {
	assets := make(map[string]embeddedAsset, len(assetTypes))
	for name, contentType := range assetTypes {
		data, err := staticFS.ReadFile("static/" + name)
		if err != nil {
			continue
		}
		sum := sha256.Sum256(data)
		assets[name] = embeddedAsset{
			contentType: contentType,
			data:        data,
			etag:        fmt.Sprintf(`"%x"`, sum[:16]),
		}
	}
	return assets
}

func etagMatches(ifNoneMatch, etag string) bool {
	for _, candidate := range strings.Split(ifNoneMatch, ",") {
		tag := strings.TrimSpace(candidate)
		if tag == "*" || tag == etag || strings.TrimPrefix(tag, "W/") == etag {
			return true
		}
	}
	return false
}

func handleAsset(w http.ResponseWriter, r *http.Request) {
	asset, ok := preloadedAssets[r.PathValue("file")]
	if !ok {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", asset.contentType)
	w.Header().Set("ETag", asset.etag)
	// 资源随二进制发布;每次校验 ETag,未变时直接 304,升级后立即拿到新样式。
	w.Header().Set("Cache-Control", "no-cache")
	if etagMatches(r.Header.Get("If-None-Match"), asset.etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	_, _ = w.Write(asset.data)
}

// currentUser 从会话 cookie 解析当前登录用户。
func (h *Handler) currentUser(r *http.Request) (string, bool) {
	c, err := r.Cookie(cookieName)
	if err != nil {
		return "", false
	}
	return h.sessions.Username(c.Value)
}

func (h *Handler) handleIndex(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.currentUser(r); !ok {
		http.Redirect(w, r, "/login", http.StatusFound)
		return
	}
	serveStatic(w, "static/index.html")
}

func (h *Handler) handleLoginPage(w http.ResponseWriter, r *http.Request) {
	serveStatic(w, "static/login.html")
}

func serveStatic(w http.ResponseWriter, path string) {
	data, err := staticFS.ReadFile(path)
	if err != nil {
		http.Error(w, "page not found", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(data)
}

func (h *Handler) handleLogin(w http.ResponseWriter, r *http.Request) {
	ip := h.clientIP(r)
	if ok, retryAfter := h.loginLimiter.allow(ip); !ok {
		secs := max(1, int(math.Ceil(retryAfter.Seconds())))
		w.Header().Set("Retry-After", strconv.Itoa(secs))
		slog.Warn("web login rate limited", "client_ip", ip, "retry_after_s", secs)
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "too many failed login attempts"})
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxLoginBody)
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		var limitErr *http.MaxBytesError
		if errors.As(err, &limitErr) {
			slog.Warn("web login request body too large", "client_ip", ip)
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		slog.Warn("web login malformed request", "client_ip", ip)
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid username or password"})
		return
	}
	if !h.validCredentials(req.Username, req.Password) {
		slog.Warn("web login failed", "client_ip", ip)
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid username or password"})
		return
	}
	h.loginLimiter.reset(ip)
	ttl := time.Duration(h.cfg.SessionHours) * time.Hour
	token := h.sessions.Create(req.Username, ttl)
	http.SetCookie(w, &http.Cookie{
		Name:     cookieName,
		Value:    token,
		Path:     "/",
		MaxAge:   int(ttl.Seconds()),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   requestIsHTTPS(r),
	})
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (h *Handler) handleLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(cookieName); err == nil {
		h.sessions.Delete(c.Value)
	}
	http.SetCookie(w, &http.Cookie{
		Name: cookieName, Value: "", Path: "/", MaxAge: -1,
		HttpOnly: true, SameSite: http.SameSiteLaxMode,
	})
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (h *Handler) handleModels(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requireSession(w, r); ok {
		h.writeModels(w, r)
	}
}

// handleModelsRefresh 立即从上游重新拉取目录,再返回与 GET 相同的数据。
func (h *Handler) handleModelsRefresh(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requireSession(w, r); !ok {
		return
	}
	if err := h.models.Refresh(r.Context()); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	h.writeModels(w, r)
}

func (h *Handler) writeModels(w http.ResponseWriter, r *http.Request) {
	raw, err := h.models.GetRaw(r.Context())
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	var upstreamBody struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &upstreamBody); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "invalid upstream models response: " + err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, struct {
		CachedAt time.Time       `json:"cached_at"`
		Data     json.RawMessage `json:"data"`
	}{h.models.CachedAt(), upstreamBody.Data})
}

// handleConfig 返回接入信息(API key 仅对已登录会话下发)、当前用户,以及有新版本时的升级信息。
func (h *Handler) handleConfig(w http.ResponseWriter, r *http.Request) {
	if username, ok := h.requireSession(w, r); ok {
		resp := map[string]any{"api_keys": h.cfg.APIKeys, "username": username}
		if h.cfg.Update != nil {
			if rel, ok := h.cfg.Update(); ok {
				resp["update"] = rel
			}
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

// requireSession 返回当前登录用户;没有有效会话时直接回 401。
func (h *Handler) requireSession(w http.ResponseWriter, r *http.Request) (string, bool) {
	username, ok := h.currentUser(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "login required"})
	}
	return username, ok
}

// validCredentials 用常量时间比较校验凭据,两个字段都比较后再合并结果。
func (h *Handler) validCredentials(username, password string) bool {
	userOK := constantTimeEquals(username, h.cfg.Username)
	passOK := constantTimeEquals(password, h.cfg.Password)
	return userOK && passOK
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// requestIsHTTPS 识别直连 TLS 或反代(ACA)转发的 HTTPS 请求。
func requestIsHTTPS(r *http.Request) bool {
	return r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https"
}
