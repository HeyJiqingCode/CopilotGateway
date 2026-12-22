package web

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// stubModels 是 ModelsSource 的测试替身。
type stubModels struct {
	raw []byte
	err error
	at  time.Time
}

func (s stubModels) GetRaw(ctx context.Context) ([]byte, error) { return s.raw, s.err }
func (s stubModels) CachedAt() time.Time                        { return s.at }
func (s stubModels) Refresh(ctx context.Context) error          { return nil }

func testConfig() Config {
	return Config{Username: "admin", Password: "pass123", SessionHours: 1}
}

func newTestMux(t *testing.T, source ModelsSource) *http.ServeMux {
	t.Helper()
	mux := http.NewServeMux()
	NewHandler(testConfig(), source).Register(mux)
	return mux
}

// doLogin 执行登录并返回会话 cookie。
func doLogin(t *testing.T, mux *http.ServeMux, username, password string) *http.Cookie {
	t.Helper()
	body := strings.NewReader(`{"username":"` + username + `","password":"` + password + `"}`)
	req := httptest.NewRequest(http.MethodPost, "/auth/login", body)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("login status = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
	}
	for _, c := range rec.Result().Cookies() {
		if c.Name == cookieName {
			return c
		}
	}
	t.Fatal("login response missing session cookie")
	return nil
}

func TestConfigFromEnv(t *testing.T) {
	tests := []struct {
		name        string
		user, pass  string
		hours       string
		wantEnabled bool
		wantHours   int
	}{
		{name: "both set enables", user: "u", pass: "p", wantEnabled: true, wantHours: 24},
		{name: "custom hours", user: "u", pass: "p", hours: "8", wantEnabled: true, wantHours: 8},
		{name: "invalid hours falls back", user: "u", pass: "p", hours: "zero", wantEnabled: true, wantHours: 24},
		{name: "missing password disables", user: "u", wantEnabled: false},
		{name: "missing username disables", pass: "p", wantEnabled: false},
		{name: "nothing set disables", wantEnabled: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("COPILOTGW_WEB_USERNAME", tt.user)
			t.Setenv("COPILOTGW_WEB_PASSWORD", tt.pass)
			t.Setenv("COPILOTGW_WEB_SESSION_HOURS", tt.hours)
			cfg, enabled := ConfigFromEnv()
			if enabled != tt.wantEnabled {
				t.Fatalf("enabled = %v, want %v", enabled, tt.wantEnabled)
			}
			if enabled && cfg.SessionHours != tt.wantHours {
				t.Errorf("SessionHours = %d, want %d", cfg.SessionHours, tt.wantHours)
			}
		})
	}
}

func TestConfigFromEnvTrustProxy(t *testing.T) {
	t.Setenv("COPILOTGW_WEB_USERNAME", "u")
	t.Setenv("COPILOTGW_WEB_PASSWORD", "p")
	for value, want := range map[string]bool{"": false, "true": true, "1": true, "yes": false} {
		t.Setenv("COPILOTGW_WEB_TRUST_PROXY", value)
		if cfg, _ := ConfigFromEnv(); cfg.TrustProxy != want {
			t.Errorf("COPILOTGW_WEB_TRUST_PROXY=%q: TrustProxy = %v, want %v", value, cfg.TrustProxy, want)
		}
	}
}

func TestLogin(t *testing.T) {
	mux := newTestMux(t, stubModels{})

	t.Run("valid credentials set session cookie", func(t *testing.T) {
		c := doLogin(t, mux, "admin", "pass123")
		if !c.HttpOnly {
			t.Error("session cookie should be HttpOnly")
		}
		if c.SameSite != http.SameSiteLaxMode {
			t.Error("session cookie should be SameSite=Lax")
		}
	})

	t.Run("wrong password rejected", func(t *testing.T) {
		body := strings.NewReader(`{"username":"admin","password":"wrong"}`)
		req := httptest.NewRequest(http.MethodPost, "/auth/login", body)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("status = %d, want 401", rec.Code)
		}
	})

	t.Run("malformed body rejected", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/auth/login", strings.NewReader("not json"))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("status = %d, want 401", rec.Code)
		}
	})

	t.Run("oversized body rejected with 413", func(t *testing.T) {
		big := `{"username":"admin","password":"` + strings.Repeat("a", maxLoginBody+64) + `"}`
		req := httptest.NewRequest(http.MethodPost, "/auth/login", strings.NewReader(big))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Errorf("status = %d, want 413", rec.Code)
		}
	})

	t.Run("repeated failed logins rate limited with 429 and Retry-After", func(t *testing.T) {
		h := NewHandler(testConfig(), stubModels{})
		now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
		h.loginLimiter.now = func() time.Time { return now }
		limitedMux := http.NewServeMux()
		h.Register(limitedMux)

		for i := range loginRateLimitMax {
			req := httptest.NewRequest(http.MethodPost, "/auth/login", strings.NewReader(`{"username":"admin","password":"wrong"}`))
			req.RemoteAddr = "203.0.113.10:12345"
			rec := httptest.NewRecorder()
			limitedMux.ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("attempt %d: status = %d, want 401", i+1, rec.Code)
			}
		}

		req := httptest.NewRequest(http.MethodPost, "/auth/login", strings.NewReader(`{"username":"admin","password":"pass123"}`))
		req.RemoteAddr = "203.0.113.10:12345"
		rec := httptest.NewRecorder()
		limitedMux.ServeHTTP(rec, req)
		if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
			t.Fatalf("status = %d, Retry-After = %q; want 429 with Retry-After", rec.Code, rec.Header().Get("Retry-After"))
		}

		// Window expires -> valid login succeeds again.
		now = now.Add(loginRateLimitWin + time.Second)
		req2 := httptest.NewRequest(http.MethodPost, "/auth/login", strings.NewReader(`{"username":"admin","password":"pass123"}`))
		req2.RemoteAddr = "203.0.113.10:12345"
		rec2 := httptest.NewRecorder()
		limitedMux.ServeHTTP(rec2, req2)
		if rec2.Code != http.StatusOK {
			t.Fatalf("after window expiry: status = %d, want 200", rec2.Code)
		}
	})
}

// tryLogin posts a password from remoteAddr with the given X-Forwarded-For lines.
func tryLogin(mux http.Handler, password, remoteAddr string, xff ...string) int {
	req := httptest.NewRequest(http.MethodPost, "/auth/login", strings.NewReader(`{"username":"admin","password":"`+password+`"}`))
	req.RemoteAddr = remoteAddr
	req.Header["X-Forwarded-For"] = xff
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec.Code
}

func TestLoginLimitIgnoresForgedForwardedFor(t *testing.T) {
	mux := newTestMux(t, stubModels{})
	for i := range loginRateLimitMax {
		tryLogin(mux, "wrong", "203.0.113.10:1000", fmt.Sprintf("198.51.100.%d", i))
	}
	if code := tryLogin(mux, "wrong", "203.0.113.10:1000", "198.51.100.200"); code != http.StatusTooManyRequests {
		t.Errorf("new X-Forwarded-For after the limit: status = %d, want 429", code)
	}
	if code := tryLogin(mux, "pass123", "198.51.100.1:1000"); code != http.StatusOK {
		t.Errorf("client whose address was forged: status = %d, want 200", code)
	}
}

func TestClientIP(t *testing.T) {
	for _, tt := range []struct {
		name       string
		trustProxy bool
		remoteAddr string
		xff        []string
		want       string
	}{
		{"direct", false, "203.0.113.10:1000", []string{"198.51.100.1"}, "203.0.113.10"},
		{"direct IPv6 counts the /64", false, "[2001:db8:1:2:3:4:5:6]:1000", nil, "2001:db8:1:2::/64"},
		{"proxy appends after a forged entry", true, "10.0.0.5:1000", []string{"1.2.3.4, 203.0.113.10"}, "203.0.113.10"},
		{"proxy adds a second header line", true, "10.0.0.5:1000", []string{"1.2.3.4", "203.0.113.10:5555"}, "203.0.113.10"},
		{"proxy sends no usable entry", true, "10.0.0.5:1000", []string{"1.2.3.4, unknown"}, "10.0.0.5"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/auth/login", nil)
			req.RemoteAddr = tt.remoteAddr
			req.Header["X-Forwarded-For"] = tt.xff
			h := NewHandler(Config{TrustProxy: tt.trustProxy}, stubModels{})
			if got := h.clientIP(req); got != tt.want {
				t.Fatalf("clientIP = %q, want %q", got, tt.want)
			}
		})
	}
}

// Requests that are already open when the limit is reached must not get a guess each.
func TestLoginLimitCountsParallelRequests(t *testing.T) {
	srv := httptest.NewServer(newTestMux(t, stubModels{}))
	defer srv.Close()
	const body = `{"username":"admin","password":"wrong"}`
	var conns []net.Conn
	for range loginRateLimitMax * 3 {
		conn, err := net.Dial("tcp", srv.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		// "Expect: 100-continue" is answered once the handler reads the body.
		fmt.Fprintf(conn, "POST /auth/login HTTP/1.1\r\nHost: x\r\nExpect: 100-continue\r\nContent-Length: %d\r\n\r\n", len(body))
		conns = append(conns, conn)
	}
	guesses := 0
	var readers []*bufio.Reader
	for _, conn := range conns {
		r := bufio.NewReader(conn)
		line, err := r.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(line, "100 Continue") {
			r.ReadString('\n')
			io.WriteString(conn, body)
			readers = append(readers, r)
		}
	}
	for _, r := range readers {
		if line, _ := r.ReadString('\n'); strings.Contains(line, "401") {
			guesses++
		}
	}
	if guesses != loginRateLimitMax {
		t.Fatalf("%d parallel requests had their password checked, want %d", guesses, loginRateLimitMax)
	}
}

func TestPageGuard(t *testing.T) {
	mux := newTestMux(t, stubModels{})

	t.Run("index without session redirects to login", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusFound {
			t.Fatalf("status = %d, want 302", rec.Code)
		}
		if loc := rec.Header().Get("Location"); loc != "/login" {
			t.Errorf("Location = %q, want /login", loc)
		}
	})

	t.Run("index with session serves page", func(t *testing.T) {
		c := doLogin(t, mux, "admin", "pass123")
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.AddCookie(c)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
			t.Errorf("Content-Type = %q, want text/html", ct)
		}
	})

	t.Run("login page is public", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/login", nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Errorf("status = %d, want 200", rec.Code)
		}
	})
}

func TestLogout(t *testing.T) {
	mux := newTestMux(t, stubModels{})

	t.Run("logout invalidates session", func(t *testing.T) {
		c := doLogin(t, mux, "admin", "pass123")

		req := httptest.NewRequest(http.MethodPost, "/auth/logout", nil)
		req.AddCookie(c)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("logout status = %d, want 200", rec.Code)
		}

		req = httptest.NewRequest(http.MethodGet, "/web/api/models", nil)
		req.AddCookie(c)
		rec = httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("after logout status = %d, want 401", rec.Code)
		}
	})
}

func TestConfigEndpoint(t *testing.T) {
	mux := http.NewServeMux()
	cfg := testConfig()
	cfg.APIKeys = []string{"sk-demo-1", "sk-demo-2"}
	NewHandler(cfg, stubModels{}).Register(mux)

	t.Run("without session returns 401", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/web/api/config", nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("status = %d, want 401", rec.Code)
		}
	})

	t.Run("with session returns api keys", func(t *testing.T) {
		c := doLogin(t, mux, "admin", "pass123")
		req := httptest.NewRequest(http.MethodGet, "/web/api/config", nil)
		req.AddCookie(c)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		var got struct {
			APIKeys  []string `json:"api_keys"`
			Username string   `json:"username"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if len(got.APIKeys) != 2 || got.APIKeys[0] != "sk-demo-1" {
			t.Errorf("api_keys = %v, want [sk-demo-1 sk-demo-2]", got.APIKeys)
		}
		if got.Username != "admin" {
			t.Errorf("username = %q, want admin", got.Username)
		}
	})
}

func TestModelsEndpoint(t *testing.T) {
	upstreamRaw := []byte(`{"object":"list","data":[{"id":"claude-fable-5","name":"Claude Fable 5"}]}`)
	fixedAt := time.Date(2026, 7, 8, 12, 0, 0, 0, time.UTC)

	t.Run("without session returns 401", func(t *testing.T) {
		mux := newTestMux(t, stubModels{raw: upstreamRaw, at: fixedAt})
		req := httptest.NewRequest(http.MethodGet, "/web/api/models", nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("status = %d, want 401", rec.Code)
		}
	})

	t.Run("with session returns cached data", func(t *testing.T) {
		mux := newTestMux(t, stubModels{raw: upstreamRaw, at: fixedAt})
		c := doLogin(t, mux, "admin", "pass123")
		req := httptest.NewRequest(http.MethodGet, "/web/api/models", nil)
		req.AddCookie(c)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
		}
		var got struct {
			CachedAt time.Time         `json:"cached_at"`
			Data     []json.RawMessage `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if !got.CachedAt.Equal(fixedAt) {
			t.Errorf("cached_at = %v, want %v", got.CachedAt, fixedAt)
		}
		if len(got.Data) != 1 {
			t.Errorf("data length = %d, want 1", len(got.Data))
		}
	})
}

func TestConfigEndpointReportsNewerRelease(t *testing.T) {
	newer := Release{Version: "v1.3.0", URL: "https://github.com/HeyJiqingCode/CopilotGateway/releases/tag/v1.3.0", Current: "1.2.0"}
	for _, tc := range []struct {
		name   string
		update func() (Release, bool)
		want   *Release
	}{
		{"newer release", func() (Release, bool) { return newer, true }, &newer},
		{"up to date", func() (Release, bool) { return Release{}, false }, nil},
		{"check disabled", nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testConfig()
			cfg.Update = tc.update
			mux := http.NewServeMux()
			NewHandler(cfg, stubModels{}).Register(mux)
			c := doLogin(t, mux, "admin", "pass123")
			req := httptest.NewRequest(http.MethodGet, "/web/api/config", nil)
			req.AddCookie(c)
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)

			var got struct {
				Update *Release `json:"update"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if (got.Update == nil) != (tc.want == nil) || (got.Update != nil && *got.Update != *tc.want) {
				t.Fatalf("update = %+v, want %+v (body %s)", got.Update, tc.want, rec.Body.String())
			}
		})
	}
}
