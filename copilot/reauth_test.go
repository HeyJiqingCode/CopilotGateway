package copilot

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

func newTestAuth(t *testing.T, githubToken string) *Auth {
	t.Helper()
	c, err := NewAuth(t.TempDir())
	if err != nil {
		t.Fatalf("NewAuth: %v", err)
	}
	c.creds.GitHubToken = githubToken
	// A refresh still saving credentials must finish before TempDir is removed.
	t.Cleanup(func() {
		c.refreshMu.Lock()
		defer c.refreshMu.Unlock()
	})
	// Never reach GitHub from tests; tests that need these steps install fakes.
	c.fetchCopilotToken = func(string) (*Token, error) {
		return nil, errors.New("copilot token fetch disabled in tests")
	}
	c.startDeviceFlow = func() (*DeviceCodeResponse, error) {
		return nil, errors.New("device flow disabled in tests")
	}
	return c
}

func TestGetValidToken_NoGitHubTokenReturnsReauthRequired(t *testing.T) {
	c := newTestAuth(t, "")

	_, err := c.GetValidToken(context.Background())

	var reauth *ReauthRequiredError
	if !errors.As(err, &reauth) {
		t.Fatalf("GetValidToken error = %v, want *ReauthRequiredError", err)
	}
}

func TestGetValidToken_RevokedGitHubTokenReturnsReauthRequired(t *testing.T) {
	c := newTestAuth(t, "gho_revoked")
	c.fetchCopilotToken = func(string) (*Token, error) {
		return nil, &TokenStatusError{StatusCode: 401}
	}

	_, err := c.GetValidToken(context.Background())

	var reauth *ReauthRequiredError
	if !errors.As(err, &reauth) {
		t.Fatalf("GetValidToken error = %v, want *ReauthRequiredError", err)
	}
	if c.creds.GitHubToken != "" {
		t.Fatalf("revoked GitHub token was kept")
	}
}

func TestGetValidToken_TransientRefreshErrorIsNotReauth(t *testing.T) {
	c := newTestAuth(t, "gho_valid")
	c.fetchCopilotToken = func(string) (*Token, error) {
		return nil, errors.New("dial tcp: i/o timeout")
	}

	_, err := c.GetValidToken(context.Background())

	var reauth *ReauthRequiredError
	if err == nil || errors.As(err, &reauth) {
		t.Fatalf("GetValidToken error = %v, want a plain refresh error", err)
	}
	if c.creds.GitHubToken != "gho_valid" {
		t.Fatalf("GitHub token was cleared on a transient error")
	}
}

func TestReauthRequiredError_MessageCarriesDeviceCode(t *testing.T) {
	err := &ReauthRequiredError{
		VerificationURI: "https://github.com/login/device",
		UserCode:        "ABCD-1234",
		ExpiresAt:       time.Date(2026, 10, 19, 12, 30, 0, 0, time.UTC),
	}

	want := "GitHub Copilot authorization required. Visit https://github.com/login/device and enter code ABCD-1234 (expires 12:30 UTC) to authorize the gateway."
	if got := err.Error(); got != want {
		t.Fatalf("Error() = %q, want %q", got, want)
	}
}

func TestReauthRequiredError_WithoutCodeAsksForAnotherRequest(t *testing.T) {
	// The next request starts a new device flow, so a restart is never needed.
	err := &ReauthRequiredError{Cause: errors.New("device code request failed with status 503")}

	want := "GitHub Copilot authorization required. Send another request to get a sign-in code. Device flow could not start: device code request failed with status 503"
	if got := err.Error(); got != want {
		t.Fatalf("Error() = %q, want %q", got, want)
	}
}

// fakeDeviceFlow scripts the GitHub device flow: each start issues the next
// code, and polls block until the test releases a result.
type fakeDeviceFlow struct {
	mu      sync.Mutex
	starts  int
	results chan pollResult
}

type pollResult struct {
	token string
	err   error
}

func installFakeDeviceFlow(c *Auth) *fakeDeviceFlow {
	f := &fakeDeviceFlow{results: make(chan pollResult, 1)}
	c.startDeviceFlow = func() (*DeviceCodeResponse, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.starts++
		return &DeviceCodeResponse{
			DeviceCode:      fmt.Sprintf("device-%d", f.starts),
			UserCode:        fmt.Sprintf("CODE-%04d", f.starts),
			VerificationURI: "https://github.com/login/device",
			ExpiresIn:       900,
			Interval:        5,
		}, nil
	}
	c.pollDeviceFlow = func(string, int, time.Duration) (string, error) {
		r := <-f.results
		return r.token, r.err
	}
	return f
}

func (f *fakeDeviceFlow) startCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.starts
}

func reauthCode(t *testing.T, c *Auth) string {
	t.Helper()
	_, err := c.GetValidToken(context.Background())
	var reauth *ReauthRequiredError
	if !errors.As(err, &reauth) {
		t.Fatalf("GetValidToken error = %v, want *ReauthRequiredError", err)
	}
	return reauth.UserCode
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestGetValidToken_ReusesOneDeviceFlowCode(t *testing.T) {
	c := newTestAuth(t, "")
	f := installFakeDeviceFlow(c)

	first, second := reauthCode(t, c), reauthCode(t, c)

	if first != "CODE-0001" || second != first {
		t.Fatalf("codes = %q, %q; want CODE-0001 twice", first, second)
	}
	if n := f.startCount(); n != 1 {
		t.Fatalf("device flow started %d times, want 1", n)
	}
	f.results <- pollResult{err: errors.New("test done")}
}

func TestGetValidToken_RecoversAfterDeviceFlowCompletes(t *testing.T) {
	c := newTestAuth(t, "")
	f := installFakeDeviceFlow(c)
	c.fetchCopilotToken = func(githubToken string) (*Token, error) {
		if githubToken != "ghu_new" {
			return nil, &TokenStatusError{StatusCode: 401}
		}
		return &Token{Token: "copilot-new", ExpiresAt: time.Now().Add(30 * time.Minute), BaseURL: DefaultBaseURL}, nil
	}

	reauthCode(t, c)
	f.results <- pollResult{token: "ghu_new"}

	waitFor(t, "recovered token", func() bool {
		tok, err := c.GetValidToken(context.Background())
		return err == nil && tok.Token == "copilot-new"
	})
	saved, err := c.storage.LoadCredentials()
	if err != nil || saved.GitHubToken != "ghu_new" {
		t.Fatalf("saved GitHub token = %q (err %v), want ghu_new", saved.GitHubToken, err)
	}
}

func TestGetValidToken_RestartsDeviceFlowAfterFailure(t *testing.T) {
	c := newTestAuth(t, "")
	f := installFakeDeviceFlow(c)

	reauthCode(t, c)
	f.results <- pollResult{err: errors.New("token error: expired_token")}

	waitFor(t, "a fresh device code", func() bool { return reauthCode(t, c) == "CODE-0002" })
	f.results <- pollResult{err: errors.New("test done")}
}

func TestGetValidToken_DeviceFlowStartFailureIsReported(t *testing.T) {
	c := newTestAuth(t, "")
	c.startDeviceFlow = func() (*DeviceCodeResponse, error) {
		return nil, errors.New("device code request failed with status 503")
	}

	_, err := c.GetValidToken(context.Background())

	var reauth *ReauthRequiredError
	if !errors.As(err, &reauth) || reauth.UserCode != "" || reauth.Cause == nil {
		t.Fatalf("GetValidToken error = %#v, want *ReauthRequiredError with Cause and no code", err)
	}
}

func TestGetValidToken_RateLimited403KeepsGitHubToken(t *testing.T) {
	c := newTestAuth(t, "gho_valid")
	c.fetchCopilotToken = func(string) (*Token, error) {
		return nil, &TokenStatusError{StatusCode: 403, RateLimited: true}
	}

	_, err := c.GetValidToken(context.Background())
	var reauth *ReauthRequiredError
	if err == nil || errors.As(err, &reauth) {
		t.Fatalf("GetValidToken error = %v, want non-reauth rate-limit error", err)
	}
	if c.creds.GitHubToken != "gho_valid" {
		t.Fatalf("rate-limited 403 cleared stored GitHub token")
	}
}

func TestGetValidToken_NearExpiryReusesUnexpiredTokenOnRefreshError(t *testing.T) {
	for _, left := range []time.Duration{30 * time.Second, 3 * time.Minute} {
		c := newTestAuth(t, "gho_valid")
		c.creds.CopilotToken = &Token{Token: "copilot-still-valid", ExpiresAt: time.Now().Add(left), BaseURL: DefaultBaseURL}
		c.fetchCopilotToken = func(string) (*Token, error) {
			return nil, errors.New("temporary 503")
		}

		tok, err := c.GetValidToken(context.Background())
		if err != nil || tok.Token != "copilot-still-valid" {
			t.Fatalf("%v left: GetValidToken = (%+v, %v), want unexpired fallback token", left, tok, err)
		}
	}
}

func TestGetValidToken_NearExpiryRefreshesInBackground(t *testing.T) {
	c := newTestAuth(t, "gho_valid")
	c.creds.CopilotToken = &Token{Token: "current", ExpiresAt: time.Now().Add(3 * time.Minute), BaseURL: DefaultBaseURL}
	release := make(chan struct{})
	c.fetchCopilotToken = func(string) (*Token, error) {
		<-release
		return &Token{Token: "fresh", ExpiresAt: time.Now().Add(30 * time.Minute), BaseURL: DefaultBaseURL}, nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	tok, err := c.GetValidToken(ctx)
	if err != nil || tok.Token != "current" {
		close(release)
		t.Fatalf("GetValidToken during a slow refresh = (%+v, %v), want the current token without waiting", tok, err)
	}

	// Joins the refresh already in flight, so it is saved before the test ends.
	done := c.refreshGroup.DoChan("refresh", func() (any, error) { return c.refreshOrReauth() })
	close(release)
	<-done
	if tok, err := c.GetValidToken(context.Background()); err != nil || tok.Token != "fresh" {
		t.Fatalf("GetValidToken after the refresh = (%+v, %v), want the fresh token", tok, err)
	}
}

func TestGetValidToken_WaitsForRefreshInLastMinute(t *testing.T) {
	c := newTestAuth(t, "gho_valid")
	c.creds.CopilotToken = &Token{Token: "about-to-expire", ExpiresAt: time.Now().Add(30 * time.Second), BaseURL: DefaultBaseURL}
	c.fetchCopilotToken = func(string) (*Token, error) {
		return &Token{Token: "fresh", ExpiresAt: time.Now().Add(30 * time.Minute), BaseURL: DefaultBaseURL}, nil
	}

	if tok, err := c.GetValidToken(context.Background()); err != nil || tok.Token != "fresh" {
		t.Fatalf("GetValidToken = (%+v, %v), want the fresh token", tok, err)
	}
}

func TestGetValidToken_DeduplicatesConcurrentRefreshAndHonorsCancel(t *testing.T) {
	c := newTestAuth(t, "gho_valid")
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	var calls int
	var callsMu sync.Mutex
	c.fetchCopilotToken = func(string) (*Token, error) {
		callsMu.Lock()
		calls++
		callsMu.Unlock()
		select {
		case started <- struct{}{}:
		default:
		}
		<-release
		return &Token{Token: "fresh", ExpiresAt: time.Now().Add(30 * time.Minute), BaseURL: DefaultBaseURL}, nil
	}

	ctxCancel, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, err := c.GetValidToken(ctxCancel)
		errCh <- err
	}()
	<-started

	// Second concurrent waiter shares the same singleflight call.
	tokCh := make(chan *Token, 1)
	go func() {
		tok, _ := c.GetValidToken(context.Background())
		tokCh <- tok
	}()

	cancel()
	if err := <-errCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled caller err = %v, want context.Canceled", err)
	}

	close(release)
	if tok := <-tokCh; tok == nil || tok.Token != "fresh" {
		t.Fatalf("waiter token = %+v, want fresh", tok)
	}
	callsMu.Lock()
	defer callsMu.Unlock()
	if calls != 1 {
		t.Fatalf("upstream token fetches = %d, want 1", calls)
	}
}

func TestPollForAccessToken_RetriesTransientErrors(t *testing.T) {
	origCheck, origStep := checkAccessTokenFunc, pollBackoffStep
	t.Cleanup(func() {
		checkAccessTokenFunc = origCheck
		pollBackoffStep = origStep
	})
	pollBackoffStep = 5 * time.Millisecond

	attempt := 0
	checkAccessTokenFunc = func(string) (string, error) {
		attempt++
		switch attempt {
		case 1:
			return "", &devicePollError{transient: true, err: errors.New("token endpoint returned status 502")}
		case 2:
			return "", &devicePollError{code: "authorization_pending", err: errors.New("token error: authorization_pending")}
		default:
			return "gho_after_retry", nil
		}
	}

	tok, err := pollForAccessToken("dev_code", 5*time.Millisecond, 2*time.Second)
	if err != nil || tok != "gho_after_retry" {
		t.Fatalf("pollForAccessToken = (%q, %v), want gho_after_retry after 502 retry", tok, err)
	}
	if attempt != 3 {
		t.Fatalf("attempts = %d, want 3", attempt)
	}
}
