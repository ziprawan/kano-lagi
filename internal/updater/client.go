package updater

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
)

// RemoteError represents a structured non-2xx HTTP error returned by the host updater.
type RemoteError struct {
	StatusCode int
	Code       string
	Stage      string
	Message    string
}

func (e *RemoteError) Error() string {
	if e.Stage != "" {
		return fmt.Sprintf("updater error %d (%s/%s): %s", e.StatusCode, e.Code, e.Stage, e.Message)
	}
	if e.Code != "" {
		return fmt.Sprintf("updater error %d (%s): %s", e.StatusCode, e.Code, e.Message)
	}
	return fmt.Sprintf("updater error %d: %s", e.StatusCode, e.Message)
}

// Client talks to the host updater daemon over a Unix domain socket.
type Client struct {
	socketPath string
	token      string
	httpClient *http.Client
}

// NewClient constructs a Unix-socket Client targeting socketPath.
func NewClient(socketPath, token string) *Client {
	dialer := &net.Dialer{}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", socketPath)
		},
	}
	return &Client{
		socketPath: socketPath,
		token:      strings.TrimSpace(token),
		httpClient: &http.Client{Transport: transport},
	}
}

// Check asks the host updater whether new commits are available on remote/branch.
func (c *Client) Check(ctx context.Context) (CheckResponse, error) {
	var resp CheckResponse
	if err := c.doPost(ctx, "/check", &resp); err != nil {
		return CheckResponse{}, err
	}
	return resp, nil
}

// Apply asks the host updater to pull, rebuild, migrate, and restart the bot.
func (c *Client) Apply(ctx context.Context) (ApplyResponse, error) {
	var resp ApplyResponse
	if err := c.doPost(ctx, "/apply", &resp); err != nil {
		return ApplyResponse{}, err
	}
	return resp, nil
}

func (c *Client) doPost(ctx context.Context, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://unix"+path, nil)
	if err != nil {
		return err
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("baca respons updater: %w", err)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var errBody ErrorResponse
		if json.Unmarshal(body, &errBody) == nil && (errBody.Code != "" || errBody.Error != "") {
			return &RemoteError{
				StatusCode: resp.StatusCode,
				Code:       errBody.Code,
				Stage:      errBody.Stage,
				Message:    errBody.Error,
			}
		}
		return &RemoteError{
			StatusCode: resp.StatusCode,
			Code:       ErrCodeInternal,
			Message:    TrimOutput(string(body), 400),
		}
	}

	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("decode respons updater: %w", err)
	}
	return nil
}
