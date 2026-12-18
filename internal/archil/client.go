// Package archil is a small client for Archil's control-plane REST API: sandboxes, their egress
// policy, disks and disk users. Only what s-claude uses is here.
package archil

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
)

// RegionBaseURL maps an Archil region to its control-plane base URL.
var RegionBaseURL = map[string]string{
	"aws-us-east-1":   "https://control.green.us-east-1.aws.prod.archil.com",
	"aws-us-west-2":   "https://control.green.us-west-2.aws.prod.archil.com",
	"aws-eu-west-1":   "https://control.green.eu-west-1.aws.prod.archil.com",
	"gcp-us-central1": "https://control.blue.us-central1.gcp.prod.archil.com",
}

func regions() string {
	var r []string
	for k := range RegionBaseURL {
		r = append(r, k)
	}
	sort.Strings(r)
	return strings.Join(r, ", ")
}

// Client talks to one region with one API key.
type Client struct {
	BaseURL string
	apiKey  string
	HTTP    *http.Client
}

// Error is an Archil API error, with its HTTP status and machine code.
type Error struct {
	Status  int
	Code    string
	Message string
}

func (e *Error) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("archil: %s (%s, HTTP %d)", e.Message, e.Code, e.Status)
	}
	return fmt.Sprintf("archil: %s (HTTP %d)", e.Message, e.Status)
}

// IsCode reports whether err is an Archil API error with the given code.
func IsCode(err error, code string) bool {
	var e *Error
	return errors.As(err, &e) && e.Code == code
}

// IsStatus reports whether err is an Archil API error with the given HTTP status.
func IsStatus(err error, status int) bool {
	var e *Error
	return errors.As(err, &e) && e.Status == status
}

// New returns a client. The key is held in memory only.
func New(baseURL, apiKey string) *Client {
	return &Client{BaseURL: strings.TrimRight(baseURL, "/"), apiKey: apiKey, HTTP: &http.Client{Timeout: 60 * time.Second}}
}

// ConfigDir is where the `archil` CLI keeps its profiles, found the way the CLI finds it:
// ARCHIL_DISK_CONFIG_DIR, else the platform's configuration folder.
func ConfigDir(getenv func(string) string, goos, home string) string {
	if v := getenv("ARCHIL_DISK_CONFIG_DIR"); v != "" {
		return v
	}
	switch goos {
	case "windows":
		if v := getenv("APPDATA"); v != "" {
			return filepath.Join(v, "Archil", "disk")
		}
		return filepath.Join(home, "AppData", "Roaming", "Archil", "disk")
	case "darwin":
		return filepath.Join(home, "Library", "Application Support", "Archil", "disk")
	}
	if v := getenv("XDG_CONFIG_HOME"); v != "" {
		return filepath.Join(v, "archil", "disk")
	}
	return filepath.Join(home, ".config", "archil", "disk")
}

// encodeURIComponent escapes s as JavaScript's encodeURIComponent does, which is how the CLI names
// a profile's key file.
func encodeURIComponent(s string) string {
	var b strings.Builder
	for _, c := range []byte(s) {
		if 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || strings.IndexByte("-_.!~*'()", c) >= 0 {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

// FromCLIProfile builds a client the way the `archil` CLI finds its key: ARCHIL_API_KEY with
// ARCHIL_REGION (or ARCHIL_BASE_URL) when set, else a profile saved by `archil login` or `archil
// profile create` (config.json and credentials/<profile>.key in ConfigDir). An empty
// profile means ARCHIL_PROFILE, else the CLI's current profile.
func FromCLIProfile(profile string) (*Client, string, error) {
	if key := strings.TrimSpace(os.Getenv("ARCHIL_API_KEY")); key != "" {
		region := os.Getenv("ARCHIL_REGION")
		base := os.Getenv("ARCHIL_BASE_URL")
		if base == "" {
			base = RegionBaseURL[region]
		}
		if base == "" {
			return nil, "", fmt.Errorf("ARCHIL_API_KEY is set but ARCHIL_REGION is not one of %s", regions())
		}
		return New(base, key), region, nil
	}
	if profile == "" {
		profile = os.Getenv("ARCHIL_PROFILE")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, "", err
	}
	dir := ConfigDir(os.Getenv, runtime.GOOS, home)
	raw, err := os.ReadFile(filepath.Join(dir, "config.json"))
	if err != nil {
		return nil, "", fmt.Errorf("no Archil key: run `archil login`, or set ARCHIL_API_KEY and ARCHIL_REGION (%w)", err)
	}
	var cfg struct {
		Profiles map[string]struct {
			Region  string `json:"region"`
			BaseURL string `json:"baseUrl"`
		} `json:"profiles"`
		CurrentProfile string `json:"currentProfile"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, "", fmt.Errorf("parsing archil CLI config: %w", err)
	}
	if profile == "" {
		profile = cfg.CurrentProfile
	}
	p, ok := cfg.Profiles[profile]
	if !ok {
		return nil, "", fmt.Errorf("archil CLI has no profile %q", profile)
	}
	key, err := os.ReadFile(filepath.Join(dir, "credentials", encodeURIComponent(profile)+".key"))
	if err != nil {
		return nil, "", fmt.Errorf("reading archil key for profile %q: %w", profile, err)
	}
	base := p.BaseURL
	if base == "" {
		base = RegionBaseURL[p.Region]
	}
	if base == "" {
		return nil, "", fmt.Errorf("unknown archil region %q", p.Region)
	}
	return New(base, strings.TrimSpace(string(key))), p.Region, nil
}

func (c *Client) do(ctx context.Context, method, path string, body, out any) error {
	_, err := c.request(ctx, method, path, body, out)
	return err
}

// doPage GETs one page of a list and returns the cursor of the next ("" at the end).
func (c *Client) doPage(ctx context.Context, path string, out any) (string, error) {
	return c.request(ctx, http.MethodGet, path, nil, out)
}

func (c *Client) request(ctx context.Context, method, path string, body, out any) (string, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return "", err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, rd)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+c.apiKey)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return "", fmt.Errorf("archil %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return "", err
	}
	var env struct {
		Success    bool            `json:"success"`
		Data       json.RawMessage `json:"data"`
		Error      string          `json:"error"`
		Message    string          `json:"message"`
		Code       string          `json:"code"`
		NextCursor string          `json:"nextCursor"`
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &env); err != nil && resp.StatusCode < 300 {
			return "", fmt.Errorf("archil %s %s: bad JSON: %w", method, path, err)
		}
	}
	if resp.StatusCode >= 300 || (len(raw) > 0 && !env.Success) {
		msg := env.Error
		if msg == "" {
			msg = env.Message
		}
		if msg == "" {
			msg = strings.TrimSpace(string(raw))
			if len(msg) > 200 {
				msg = msg[:200]
			}
		}
		return "", &Error{Status: resp.StatusCode, Code: env.Code, Message: msg}
	}
	if out != nil && len(env.Data) > 0 && string(env.Data) != "null" {
		return env.NextCursor, json.Unmarshal(env.Data, out)
	}
	return env.NextCursor, nil
}

// Mount attaches an Archil disk to a sandbox.
type Mount struct {
	DiskID       string `json:"disk_id"`
	Path         string `json:"path,omitempty"`
	Subdirectory string `json:"subdirectory,omitempty"`
	ReadOnly     bool   `json:"read_only,omitempty"`
	Conditional  bool   `json:"conditional,omitempty"`
}

// CreateSandbox is the body of POST /api/sandboxes.
type CreateSandbox struct {
	Name           string            `json:"name,omitempty"`
	VCPUCount      int               `json:"vcpu_count,omitempty"`
	MemSizeMiB     int               `json:"mem_size_mib,omitempty"`
	BaseImage      string            `json:"base_image,omitempty"`
	Env            map[string]string `json:"env,omitempty"`
	Mounts         []Mount           `json:"mounts,omitempty"`
	MaxTTLSeconds  int               `json:"max_ttl_seconds,omitempty"`
	IdleTTLSeconds *int              `json:"idle_ttl_seconds,omitempty"`
}

// Sandbox is what the API reports about a sandbox.
type Sandbox struct {
	ID             string            `json:"sandbox_id"`
	Name           string            `json:"name"`
	Status         string            `json:"status"`
	VCPUCount      int               `json:"vcpu_count"`
	MemSizeMiB     int               `json:"mem_size_mib"`
	MaxTTLSeconds  int               `json:"max_ttl_seconds"`
	IdleTTLSeconds int               `json:"idle_ttl_seconds"`
	OnTimeout      string            `json:"on_timeout"`
	CreatedAt      time.Time         `json:"created_at"`
	Labels         map[string]string `json:"labels"`
	LastActiveAt   time.Time         `json:"last_active_at"`
	BaseImage      string            `json:"base_image"`
	Mounts         []Mount           `json:"mounts"`
}

// Sandbox states as the API reports them.
const (
	StatusPending = "pending"
	StatusRunning = "running"
	StatusPaused  = "paused"
	StatusStopped = "stopped"
)

func (c *Client) CreateSandbox(ctx context.Context, req CreateSandbox) (*Sandbox, error) {
	var s Sandbox
	return &s, c.do(ctx, http.MethodPost, "/api/sandboxes", req, &s)
}

func (c *Client) GetSandbox(ctx context.Context, id string) (*Sandbox, error) {
	var s Sandbox
	return &s, c.do(ctx, http.MethodGet, "/api/sandboxes/"+url.PathEscape(id), nil, &s)
}

// ListSandboxes returns every sandbox of the account, a page at a time. A cursor seen before is
// an error, never a short list: a caller may act on a sandbox being absent.
func (c *Client) ListSandboxes(ctx context.Context) ([]Sandbox, error) {
	var all []Sandbox
	cursor := ""
	seen := map[string]bool{}
	for {
		q := url.Values{"limit": {"100"}}
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		var out struct {
			Sandboxes []Sandbox `json:"sandboxes"`
		}
		next, err := c.doPage(ctx, "/api/sandboxes?"+q.Encode(), &out)
		if err != nil {
			return nil, err
		}
		all = append(all, out.Sandboxes...)
		if next == "" {
			return all, nil
		}
		if seen[next] || next == cursor {
			return nil, fmt.Errorf("listing sandboxes: Archil returned the cursor %q twice", next)
		}
		seen[next] = true
		cursor = next
	}
}

// FindByName returns the sandbox with this name, or nil if there is none.
func (c *Client) FindByName(ctx context.Context, name string) (*Sandbox, error) {
	all, err := c.ListSandboxes(ctx)
	if err != nil {
		return nil, err
	}
	for i := range all {
		if all[i].Name == name {
			return &all[i], nil
		}
	}
	return nil, nil
}

func (c *Client) action(ctx context.Context, id, verb string, body any) (*Sandbox, error) {
	var s Sandbox
	return &s, c.do(ctx, http.MethodPost, "/api/sandboxes/"+url.PathEscape(id)+"/"+verb, body, &s)
}

func (c *Client) Pause(ctx context.Context, id string) error {
	_, err := c.action(ctx, id, "pause", nil)
	return err
}
func (c *Client) Resume(ctx context.Context, id string) error {
	_, err := c.action(ctx, id, "resume", nil)
	return err
}
func (c *Client) Start(ctx context.Context, id string) error {
	_, err := c.action(ctx, id, "start", nil)
	return err
}
func (c *Client) Stop(ctx context.Context, id string) error {
	_, err := c.action(ctx, id, "stop", nil)
	return err
}

// Fork copies a sandbox. A stopped source forks from its disk alone.
// Fork copies a sandbox under a new name, with these labels (nil keeps the source's).
func (c *Client) Fork(ctx context.Context, id, name string, labels map[string]string) (*Sandbox, error) {
	body := map[string]any{"name": name}
	if labels != nil {
		body["labels"] = labels
	}
	return c.action(ctx, id, "fork", body)
}

func (c *Client) DeleteSandbox(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodDelete, "/api/sandboxes/"+url.PathEscape(id), nil, nil)
}

// Egress is a sandbox's outbound network policy. Deny wins over allow.
type Egress struct {
	Default string   `json:"default"`
	Allow   []string `json:"allow,omitempty"`
	Deny    []string `json:"deny,omitempty"`
}

// SetEgress replaces the egress policy of a running sandbox. Forks of a stopped sandbox keep it.
func (c *Client) SetEgress(ctx context.Context, id string, e Egress) error {
	return c.do(ctx, http.MethodPut, "/api/sandboxes/"+url.PathEscape(id)+"/network", map[string]Egress{"egress": e}, nil)
}

// Settled reports whether a status is stable rather than on its way somewhere
// (pending, pausing, stopping).
func Settled(status string) bool {
	switch status {
	case StatusRunning, StatusPaused, StatusStopped, "exited", "failed":
		return true
	}
	return false
}

// WaitSettled polls until the sandbox's status is stable, and returns it.
func (c *Client) WaitSettled(ctx context.Context, id string) (*Sandbox, error) {
	delay := 250 * time.Millisecond
	for {
		s, err := c.GetSandbox(ctx, id)
		if err != nil {
			return nil, err
		}
		if Settled(s.Status) {
			return s, nil
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("waiting for sandbox %s to settle (last %s): %w", id, s.Status, ctx.Err())
		case <-time.After(delay):
		}
		if delay < 2*time.Second {
			delay *= 2
		}
	}
}

// WaitStatus polls until the sandbox reaches want, or fails on ctx.
func (c *Client) WaitStatus(ctx context.Context, id, want string) (*Sandbox, error) {
	delay := 250 * time.Millisecond
	for {
		s, err := c.GetSandbox(ctx, id)
		if err == nil && s.Status == want {
			return s, nil
		}
		select {
		case <-ctx.Done():
			last := "unknown"
			if s != nil {
				last = s.Status
			}
			return nil, fmt.Errorf("waiting for sandbox %s to be %s (last %s): %w", id, want, last, ctx.Err())
		case <-time.After(delay):
		}
		if delay < 2*time.Second {
			delay *= 2
		}
	}
}

// CreateDisk makes an Archil-managed disk and returns its id (dsk-…).
func (c *Client) CreateDisk(ctx context.Context, name string) (string, error) {
	var out struct {
		DiskID string `json:"diskId"`
	}
	err := c.do(ctx, http.MethodPost, "/api/disks", map[string]string{"name": name}, &out)
	return out.DiskID, err
}

// SetTimeout gives a running sandbox a new session timeout (seconds from now) and idle timeout.
func (c *Client) SetTimeout(ctx context.Context, id string, timeoutSeconds, idleTTLSeconds int) error {
	body := map[string]int{"timeout": timeoutSeconds, "idle_ttl_seconds": idleTTLSeconds}
	return c.do(ctx, http.MethodPost, "/api/sandboxes/"+url.PathEscape(id)+"/timeout", body, nil)
}

// PortToken lets its holder reach one port of one sandbox through Archil's port ingress:
// https://Hostname/ with the header X-Archil-Token: Token on each connection's first request.
type PortToken struct {
	ID       string `json:"id"`
	Token    string `json:"token"`
	Hostname string `json:"hostname"`
	Port     int    `json:"port"`
}

// CreatePortToken mints a token for port of sandbox id that never expires (it is revoked with
// DeletePortToken).
func (c *Client) CreatePortToken(ctx context.Context, id string, port int) (*PortToken, error) {
	var out PortToken
	err := c.do(ctx, http.MethodPost, "/api/sandboxes/"+url.PathEscape(id)+"/port-tokens", map[string]int{"port": port}, &out)
	if err == nil && (out.ID == "" || out.Token == "" || out.Hostname == "") {
		err = errors.New("archil returned an incomplete port token")
	}
	return &out, err
}

// DeletePortToken revokes a port token. One that is already gone is not an error.
func (c *Client) DeletePortToken(ctx context.Context, sandboxID, tokenID string) error {
	err := c.do(ctx, http.MethodDelete, "/api/sandboxes/"+url.PathEscape(sandboxID)+"/port-tokens/"+url.PathEscape(tokenID), nil, nil)
	if IsStatus(err, 404) {
		return nil
	}
	return err
}
