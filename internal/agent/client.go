package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

var errUnauthorized = errors.New("unauthorized")

// client talks to the backend's internal API as this runner.
type client struct {
	base  string
	http  *http.Client
	mu    sync.Mutex
	token string
	creds credentials
}

func newClient(base string) *client {
	return &client{base: strings.TrimRight(base, "/"), http: &http.Client{Timeout: 75 * time.Second}}
}

func (c *client) do(ctx context.Context, method, path string, body, out any, auth bool) (int, error) {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, err
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, r)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	if auth {
		c.mu.Lock()
		req.Header.Set("Authorization", c.token)
		c.mu.Unlock()
	}
	res, err := c.http.Do(req)
	if err != nil {
		return 0, err
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(res.Body)
	if res.StatusCode == http.StatusUnauthorized && auth {
		return res.StatusCode, errUnauthorized
	}
	if res.StatusCode >= 300 {
		return res.StatusCode, fmt.Errorf("%s %s: %s: %s", method, path, res.Status, strings.TrimSpace(string(data)))
	}
	if out != nil && len(data) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return res.StatusCode, err
		}
	}
	return res.StatusCode, nil
}

func (c *client) login(ctx context.Context) error {
	var res struct {
		Token string `json:"token"`
	}
	_, err := c.do(ctx, http.MethodPost, "/api/collections/runners/auth-with-password",
		map[string]string{"identity": c.creds.Name, "password": c.creds.Secret}, &res, false)
	if err != nil {
		return err
	}
	c.mu.Lock()
	c.token = res.Token
	c.mu.Unlock()
	return nil
}

func (c *client) tokenValue() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.token
}

// call makes an authenticated request, logging in again once if the token was refused.
func (c *client) call(ctx context.Context, method, path string, body, out any) (int, error) {
	status, err := c.do(ctx, method, path, body, out, true)
	if errors.Is(err, errUnauthorized) {
		if err := c.login(ctx); err != nil {
			return 0, err
		}
		status, err = c.do(ctx, method, path, body, out, true)
	}
	return status, err
}
