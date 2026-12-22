// Package unifi reserves fixed IPs for Lattice VMs on a UniFi Network
// controller (APL-930). It uses the controller's classic client API under
// UniFi OS (/proxy/network/api/s/<site>/...) with an X-API-KEY header:
// a fixed IP is a "user" (known client) record with use_fixedip.
package unifi

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"
)

// Client talks to one site.
type Client struct {
	BaseURL, APIKey, Site string
	First, Last           netip.Addr
	HTTP                  *http.Client
	// TLSMode is how the controller's certificate is trusted (TLSMode*).
	TLSMode string
}

// New returns nil, nil when UniFi is not configured (url or key empty).
func New(baseURL, apiKey, site, ipRange string, tlsOpt TLSOptions) (*Client, error) {
	if baseURL == "" || apiKey == "" {
		return nil, nil
	}
	first, last, err := ParseRange(ipRange)
	if err != nil {
		return nil, err
	}
	if site == "" {
		site = "default"
	}
	cfg, mode, err := TLSConfig(tlsOpt)
	if err != nil {
		return nil, err
	}
	hc := &http.Client{Timeout: 15 * time.Second}
	if cfg != nil {
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.TLSClientConfig = cfg
		hc.Transport = tr
	}
	return &Client{BaseURL: strings.TrimRight(baseURL, "/"), APIKey: apiKey, Site: site, First: first, Last: last,
		HTTP: hc, TLSMode: mode}, nil
}

// ParseRange parses "a.b.c.d-a.b.c.e" (IPv4, first <= last).
func ParseRange(s string) (netip.Addr, netip.Addr, error) {
	a, b, ok := strings.Cut(strings.TrimSpace(s), "-")
	if !ok {
		return netip.Addr{}, netip.Addr{}, fmt.Errorf("UNIFI_IP_RANGE must be first-last, got %q", s)
	}
	first, err1 := netip.ParseAddr(strings.TrimSpace(a))
	last, err2 := netip.ParseAddr(strings.TrimSpace(b))
	if err1 != nil || err2 != nil || !first.Is4() || !last.Is4() || last.Less(first) {
		return netip.Addr{}, netip.Addr{}, fmt.Errorf("UNIFI_IP_RANGE %q is not an IPv4 range", s)
	}
	return first, last, nil
}

// PickFree returns the first address in [first, last] not in used.
func PickFree(first, last netip.Addr, used map[string]bool) (netip.Addr, bool) {
	lo := binary.BigEndian.Uint32(first.AsSlice())
	hi := binary.BigEndian.Uint32(last.AsSlice())
	for n := lo; n <= hi && n >= lo; n++ {
		var b [4]byte
		binary.BigEndian.PutUint32(b[:], n)
		a := netip.AddrFrom4(b)
		if !used[a.String()] {
			return a, true
		}
	}
	return netip.Addr{}, false
}

type user struct {
	ID         string `json:"_id,omitempty"`
	MAC        string `json:"mac"`
	Name       string `json:"name,omitempty"`
	UseFixedIP bool   `json:"use_fixedip"`
	FixedIP    string `json:"fixed_ip,omitempty"`
	NetworkID  string `json:"network_id,omitempty"`
}

type envelope struct {
	Meta struct {
		RC  string `json:"rc"`
		Msg string `json:"msg"`
	} `json:"meta"`
	Data []user `json:"data"`
}

func (c *Client) do(ctx context.Context, method, path string, body any) ([]user, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+"/proxy/network/api/s/"+c.Site+path, rd)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-API-KEY", c.APIKey)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	var env envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("unifi %s %s: HTTP %d, unreadable body", method, path, resp.StatusCode)
	}
	if resp.StatusCode >= 300 || env.Meta.RC != "ok" {
		return nil, fmt.Errorf("unifi %s %s: HTTP %d %s", method, path, resp.StatusCode, env.Meta.Msg)
	}
	return env.Data, nil
}

// Reservation is a fixed IP held for a MAC.
type Reservation struct {
	ID, IP string
}

// Reserve gives mac a fixed IP from the range, skipping addresses any known
// client already holds and those in alsoUsed (e.g. other VMs' IPs). A MAC
// that already has a fixed IP keeps it.
func (c *Client) Reserve(ctx context.Context, mac, name string, alsoUsed []string) (Reservation, error) {
	mac = strings.ToLower(mac)
	users, err := c.do(ctx, http.MethodGet, "/rest/user", nil)
	if err != nil {
		return Reservation{}, err
	}
	used := map[string]bool{}
	for _, ip := range alsoUsed {
		used[ip] = true
	}
	var existing *user
	for i, u := range users {
		if u.UseFixedIP && u.FixedIP != "" {
			used[u.FixedIP] = true
		}
		if strings.EqualFold(u.MAC, mac) {
			existing = &users[i]
		}
	}
	if existing != nil && existing.UseFixedIP && existing.FixedIP != "" {
		return Reservation{ID: existing.ID, IP: existing.FixedIP}, nil
	}
	ip, ok := PickFree(c.First, c.Last, used)
	if !ok {
		return Reservation{}, fmt.Errorf("no free address in %s-%s", c.First, c.Last)
	}
	u := user{MAC: mac, Name: name, UseFixedIP: true, FixedIP: ip.String()}
	var out []user
	if existing != nil {
		out, err = c.do(ctx, http.MethodPut, "/rest/user/"+existing.ID, u)
	} else {
		out, err = c.do(ctx, http.MethodPost, "/rest/user", u)
	}
	if err != nil {
		return Reservation{}, err
	}
	if len(out) == 0 || out[0].ID == "" {
		return Reservation{}, fmt.Errorf("unifi returned no client record")
	}
	return Reservation{ID: out[0].ID, IP: ip.String()}, nil
}

// Release forgets the client (and so its fixed IP).
func (c *Client) Release(ctx context.Context, mac string) error {
	if _, err := net.ParseMAC(mac); err != nil {
		return err
	}
	_, err := c.do(ctx, http.MethodPost, "/cmd/stamgr", map[string]any{"cmd": "forget-sta", "macs": []string{strings.ToLower(mac)}})
	return err
}
