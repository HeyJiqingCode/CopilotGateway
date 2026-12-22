package copilot

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

type Auth struct {
	storage      *TokenStorage
	mu           sync.RWMutex
	creds        *StoredCredentials
	refreshMu    sync.Mutex // serializes refresh/device-flow state updates
	refreshGroup singleflight.Group

	// Network steps, replaceable in tests.
	fetchCopilotToken func(githubToken string) (*Token, error)
	startDeviceFlow   func() (*DeviceCodeResponse, error)
	pollDeviceFlow    func(deviceCode string, interval int, timeout time.Duration) (string, error)

	// pending is the background device flow started when no usable GitHub
	// authorization exists; guarded by refreshMu.
	pending *pendingDeviceFlow
}

// NewAuth loads the stored GitHub and Copilot tokens from tokenDir.
func NewAuth(tokenDir string) (*Auth, error) {
	storage, err := NewTokenStorage(tokenDir)
	if err != nil {
		return nil, fmt.Errorf("failed to create token storage: %w", err)
	}

	creds, err := storage.LoadCredentials()
	if err != nil {
		return nil, fmt.Errorf("failed to load credentials: %w", err)
	}

	return &Auth{
		storage:           storage,
		creds:             creds,
		fetchCopilotToken: FetchToken,
		startDeviceFlow:   InitiateDeviceFlow,
		pollDeviceFlow:    PollForAccessToken,
	}, nil
}

// GetValidToken returns a valid Copilot token, performing authentication if necessary.
// Concurrent refresh attempts share one upstream call via singleflight and honor ctx cancellation.
func (c *Auth) GetValidToken(ctx context.Context) (*Token, error) {
	// Fast path: check with read lock only
	if token := c.usableToken(); token != nil {
		return token, nil
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	ch := c.refreshGroup.DoChan("refresh", func() (any, error) {
		return c.refreshOrReauth()
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case res := <-ch:
		if res.Err != nil {
			return nil, res.Err
		}
		return res.Val.(*Token), nil
	}
}

func (c *Auth) refreshOrReauth() (*Token, error) {
	c.refreshMu.Lock()
	defer c.refreshMu.Unlock()

	if token := c.usableToken(); token != nil {
		return token, nil
	}

	c.mu.RLock()
	hasGitHubToken := c.creds.GitHubToken != ""
	c.mu.RUnlock()

	if hasGitHubToken {
		err := c.refreshCopilotToken()
		if err == nil {
			c.mu.RLock()
			token := c.creds.CopilotToken
			c.mu.RUnlock()
			return token, nil
		}
		slog.Error("failed to refresh copilot token with stored GitHub token", "error", err)
		// A transient failure keeps the stored token; if the cached Copilot token
		// has not actually expired yet (e.g. inside the 5-minute refresh buffer),
		// keep serving with it rather than failing live requests.
		if !IsAuthStatusError(err) {
			if fallback := c.unexpiredToken(); fallback != nil {
				slog.Warn("copilot token refresh failed; reusing unexpired token", "expires_at", fallback.ExpiresAt)
				return fallback, nil
			}
			return nil, err
		}
	}

	return nil, c.reauthRequired()
}

// usableToken returns the cached Copilot token unless it is near expiry.
func (c *Auth) usableToken() *Token {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.creds.CopilotToken.IsTokenUsable() {
		return c.creds.CopilotToken
	}
	return nil
}

// unexpiredToken returns the cached Copilot token if it has not yet expired.
func (c *Auth) unexpiredToken() *Token {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.creds.CopilotToken.IsNotExpired() {
		return c.creds.CopilotToken
	}
	return nil
}

// GetToken returns a valid Copilot bearer token string. It satisfies the
// TokenProvider interface.
func (c *Auth) GetToken(ctx context.Context) (string, error) {
	tok, err := c.GetValidToken(ctx)
	if err != nil {
		return "", err
	}
	return tok.Token, nil
}

// GetBaseURL returns the base URL for API calls
func (c *Auth) GetBaseURL() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.creds.CopilotToken != nil {
		return c.creds.CopilotToken.BaseURL
	}
	return DefaultBaseURL
}

// Start gets the first Copilot token at startup without waiting for the user.
// Without usable GitHub authorization it prints the sign-in prompt to out; the
// device flow polls in the background and requests get a 403 carrying the same
// code until the user signs in. Other failures keep the stored token and are
// retried by the next request.
func (c *Auth) Start(ctx context.Context, out io.Writer) {
	_, err := c.GetValidToken(ctx)
	var reauth *ReauthRequiredError
	if !errors.As(err, &reauth) || reauth.UserCode == "" {
		return
	}
	fmt.Fprintf(out, "\n🔐 GitHub Authentication Required\n")
	fmt.Fprintf(out, "Please visit: %s\n", reauth.VerificationURI)
	fmt.Fprintf(out, "Enter code: %s\n\n", reauth.UserCode)
	fmt.Fprintf(out, "Waiting for authorization in the background (code expires %s)...\n\n", reauth.ExpiresAt.UTC().Format("15:04 UTC"))
}

func (c *Auth) refreshCopilotToken() error {
	start := time.Now()
	slog.Info("refreshing Copilot token")

	c.mu.RLock()
	githubToken := c.creds.GitHubToken
	c.mu.RUnlock()

	copilotToken, err := c.fetchCopilotToken(githubToken)
	if err != nil {
		if IsAuthStatusError(err) {
			slog.Warn("stored GitHub token is no longer accepted; clearing credentials")
			if clearErr := c.clearStoredTokens(); clearErr != nil {
				slog.Warn("failed to clear invalid credentials", "error", clearErr)
			}
		}
		return err
	}

	c.mu.Lock()
	c.creds.CopilotToken = copilotToken
	credsCopy := *c.creds
	c.mu.Unlock()

	// Save credentials to disk
	if err := c.storage.SaveCredentials(&credsCopy); err != nil {
		slog.Warn("failed to save credentials", "error", err)
	}

	slog.Info("copilot token refreshed", "expires_at", copilotToken.ExpiresAt, "base_url", copilotToken.BaseURL, "duration_ms", time.Since(start).Milliseconds())
	return nil
}

func (c *Auth) clearStoredTokens() error {
	c.mu.Lock()
	c.creds.GitHubToken = ""
	c.creds.CopilotToken = nil
	credsCopy := *c.creds
	c.mu.Unlock()

	if err := c.storage.SaveCredentials(&credsCopy); err != nil {
		return fmt.Errorf("failed to save cleared credentials: %w", err)
	}
	return nil
}
