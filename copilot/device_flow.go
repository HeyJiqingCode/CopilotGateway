package copilot

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	GitHubClientID      = "Iv1.b507a08c87ecfe98"
	GitHubDeviceCodeURL = "https://github.com/login/device/code"
	GitHubTokenURL      = "https://github.com/login/oauth/access_token"
	GitHubScope         = "read:user"
	maxPollInterval     = 30 * time.Second
)

type DeviceCodeResponse struct {
	DeviceCode      string `json:"device_code"`
	UserCode        string `json:"user_code"`
	VerificationURI string `json:"verification_uri"`
	ExpiresIn       int    `json:"expires_in"`
	Interval        int    `json:"interval"`
}

type AccessTokenResponse struct {
	AccessToken string `json:"access_token"`
	Error       string `json:"error"`
}

type devicePollError struct {
	code      string
	transient bool
	err       error
}

func (e *devicePollError) Error() string { return e.err.Error() }
func (e *devicePollError) Unwrap() error { return e.err }

var (
	checkAccessTokenFunc = checkAccessToken
	pollBackoffStep      = 5 * time.Second
)

// InitiateDeviceFlow starts the GitHub Device Flow OAuth process
func InitiateDeviceFlow() (*DeviceCodeResponse, error) {
	data := url.Values{
		"client_id": {GitHubClientID},
		"scope":     {GitHubScope},
	}

	req, err := http.NewRequest("POST", GitHubDeviceCodeURL, strings.NewReader(data.Encode()))
	if err != nil {
		return nil, fmt.Errorf("failed to create device code request: %w", err)
	}

	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := sharedHTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to request device code: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("device code request failed with status %d", resp.StatusCode)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response body: %w", err)
	}

	var deviceResp DeviceCodeResponse
	if err := json.Unmarshal(body, &deviceResp); err != nil {
		return nil, fmt.Errorf("failed to parse device code response: %w", err)
	}

	return &deviceResp, nil
}

// PollForAccessToken polls GitHub for the access token after user authorization.
// Per RFC 8628 §3.5, transient network/5xx errors and slow_down back off rather
// than aborting and invalidating the user's active device code.
func PollForAccessToken(deviceCode string, interval int, timeout time.Duration) (string, error) {
	pollInterval := time.Duration(interval) * time.Second
	if pollInterval <= 0 {
		pollInterval = 5 * time.Second
	}
	return pollForAccessToken(deviceCode, pollInterval, timeout)
}

func pollForAccessToken(deviceCode string, pollInterval, timeout time.Duration) (string, error) {
	timeoutTimer := time.NewTimer(timeout)
	pollTicker := time.NewTicker(pollInterval)
	defer timeoutTimer.Stop()
	defer pollTicker.Stop()

	for {
		select {
		case <-timeoutTimer.C:
			return "", fmt.Errorf("polling timeout exceeded")
		case <-pollTicker.C:
			token, err := checkAccessTokenFunc(deviceCode)
			if err != nil {
				var pe *devicePollError
				if errors.As(err, &pe) {
					switch {
					case pe.code == "authorization_pending":
						continue
					case pe.code == "slow_down":
						pollInterval = min(pollInterval+pollBackoffStep, maxPollInterval)
						pollTicker.Reset(pollInterval)
						continue
					case pe.transient:
						pollInterval = min(pollInterval+pollBackoffStep, maxPollInterval)
						pollTicker.Reset(pollInterval)
						slog.Warn("device flow poll hit transient error; backing off", "error", err, "next_interval", pollInterval)
						continue
					}
				}
				return "", err
			}
			if token != "" {
				return token, nil
			}
		}
	}
}

func checkAccessToken(deviceCode string) (string, error) {
	data := url.Values{
		"client_id":   {GitHubClientID},
		"device_code": {deviceCode},
		"grant_type":  {"urn:ietf:params:oauth:grant-type:device_code"},
	}

	req, err := http.NewRequest("POST", GitHubTokenURL, strings.NewReader(data.Encode()))
	if err != nil {
		return "", fmt.Errorf("failed to create access token request: %w", err)
	}

	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := sharedHTTPClient.Do(req)
	if err != nil {
		return "", &devicePollError{transient: true, err: fmt.Errorf("failed to check access token: %w", err)}
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests {
		return "", &devicePollError{transient: true, err: fmt.Errorf("token endpoint returned status %d", resp.StatusCode)}
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", &devicePollError{transient: true, err: fmt.Errorf("failed to read response body: %w", err)}
	}

	var tokenResp AccessTokenResponse
	if err := json.Unmarshal(body, &tokenResp); err != nil {
		return "", &devicePollError{transient: true, err: fmt.Errorf("failed to parse token response: %w", err)}
	}

	if tokenResp.Error != "" {
		return "", &devicePollError{code: tokenResp.Error, err: fmt.Errorf("token error: %s", tokenResp.Error)}
	}

	return tokenResp.AccessToken, nil
}
