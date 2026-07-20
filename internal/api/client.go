package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// defaultTimeout is the per-request timeout applied to the underlying
// http.Client. The controller API is expected to respond quickly (it does
// not proxy to slow upstreams), so 10s comfortably covers Redis/PostgreSQL
// round trips plus retries.
const defaultTimeout = 10 * time.Second

// Client is a minimal HTTP client for the pba-controller API. It depends
// only on net/http and encoding/json so it can be imported by pba-agent (and
// other tooling) without pulling in redisstore or govici.
type Client struct {
	baseURL string
	token   string
	hc      *http.Client
}

// New returns a Client for the controller at baseURL, authenticating with
// token via "Authorization: Bearer <token>" on every request.
func New(baseURL, token string) *Client {
	return &Client{
		baseURL: strings.TrimRight(baseURL, "/"),
		token:   token,
		hc:      &http.Client{Timeout: defaultTimeout},
	}
}

// Allocate calls POST /v1/allocate.
func (c *Client) Allocate(ctx context.Context, req AllocateRequest) (Lease, error) {
	var resp AllocateResponse
	if err := c.do(ctx, http.MethodPost, "/v1/allocate", req, &resp); err != nil {
		return Lease{}, err
	}
	return resp.Lease, nil
}

// Release calls POST /v1/release.
func (c *Client) Release(ctx context.Context, req ReleaseRequest) error {
	return c.do(ctx, http.MethodPost, "/v1/release", req, nil)
}

// Reconcile calls POST /v1/reconcile and returns the resulting active lease set.
func (c *Client) Reconcile(ctx context.Context, req ReconcileRequest) (LeasesResponse, error) {
	var resp LeasesResponse
	if err := c.do(ctx, http.MethodPost, "/v1/reconcile", req, &resp); err != nil {
		return LeasesResponse{}, err
	}
	return resp, nil
}

// ListLeases calls GET /v1/leases.
func (c *Client) ListLeases(ctx context.Context) ([]Lease, error) {
	var resp LeasesResponse
	if err := c.do(ctx, http.MethodGet, "/v1/leases", nil, &resp); err != nil {
		return nil, err
	}
	return resp.Leases, nil
}

func (c *Client) do(ctx context.Context, method, path string, reqBody, respBody interface{}) error {
	var bodyReader io.Reader
	if reqBody != nil {
		data, err := json.Marshal(reqBody)
		if err != nil {
			return fmt.Errorf("marshal request: %w", err)
		}
		bodyReader = bytes.NewReader(data)
	}

	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, bodyReader)
	if err != nil {
		return fmt.Errorf("new request %s %s: %w", method, path, err)
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "Bearer "+c.token)

	resp, err := c.hc.Do(req)
	if err != nil {
		return fmt.Errorf("http %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		var errResp ErrorResponse
		if jsonErr := json.Unmarshal(data, &errResp); jsonErr == nil && errResp.Error != "" {
			return fmt.Errorf("%s %s: %s (status %d)", method, path, errResp.Error, resp.StatusCode)
		}
		return fmt.Errorf("%s %s: unexpected status %d: %s", method, path, resp.StatusCode, string(data))
	}

	if respBody != nil {
		if err := json.NewDecoder(resp.Body).Decode(respBody); err != nil {
			return fmt.Errorf("decode response %s %s: %w", method, path, err)
		}
	}
	return nil
}
