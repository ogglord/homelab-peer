package peerclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

var (
	tailnetIPv4Prefix = netip.MustParsePrefix("100.64.0.0/10")
	tailnetIPv6Prefix = netip.MustParsePrefix("fd7a:115c:a1e0::/48")
)

// IsTailnetIP reports whether raw is a Tailscale IPv4 (CGNAT) or IPv6 (ULA) address.
func IsTailnetIP(raw string) bool {
	addr, err := netip.ParseAddr(raw)
	if err != nil {
		return false
	}
	addr = addr.Unmap()
	return tailnetIPv4Prefix.Contains(addr) || tailnetIPv6Prefix.Contains(addr)
}

func unixClient(socket string) *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", socket)
			},
		},
	}
}

// DataAddrFromSocket queries a local tailscaled unix socket's LocalAPI
// (GET /localapi/v0/status) and returns Self.TailscaleIPs' first IPv4 address.
// Returns "" on any error or when no IPv4 address is reported.
func DataAddrFromSocket(ctx context.Context, socket string) string {
	if socket == "" {
		return ""
	}
	tctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	hc := unixClient(socket)
	defer hc.CloseIdleConnections()
	req, err := http.NewRequestWithContext(tctx, http.MethodGet, "http://local-tailscaled.sock/localapi/v0/status", nil)
	if err != nil {
		return ""
	}
	resp, err := hc.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	var status struct {
		Self struct {
			TailscaleIPs []string `json:"TailscaleIPs"`
		} `json:"Self"`
	}
	if json.NewDecoder(resp.Body).Decode(&status) != nil {
		return ""
	}
	for _, raw := range status.Self.TailscaleIPs {
		if addr, err := netip.ParseAddr(raw); err == nil && addr.Is4() {
			return addr.String()
		}
	}
	return ""
}

// LocalWhoIs queries the local tailscaled (LocalAPI unix socket on Linux, or
// `tailscale whois --json` on macOS) for addr and returns the resolved node
// name. When socket is non-empty, that unix socket is used directly.
func LocalWhoIs(ctx context.Context, socket, addr string) (string, error) {
	if addr == "" {
		return "", errors.New("address is empty")
	}
	tctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if socket != "" {
		return whoIsSocket(tctx, socket, addr)
	}
	if runtime.GOOS == "darwin" {
		return whoIsCLI(tctx, addr)
	}
	for _, s := range []string{"/run/tailscale/tailscaled.sock", "/var/run/tailscale/tailscaled.sock"} {
		if _, err := os.Stat(s); err != nil {
			continue
		}
		return whoIsSocket(tctx, s, addr)
	}
	return "", errors.New("tailscaled socket not found")
}

func whoIsSocket(ctx context.Context, socket, addr string) (string, error) {
	hc := unixClient(socket)
	defer hc.CloseIdleConnections()
	u := "http://local-tailscaled.sock/localapi/v0/whois?addr=" + url.QueryEscape(addr)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		msg := strings.TrimSpace(string(body))
		if msg == "" {
			msg = resp.Status
		}
		return "", fmt.Errorf("localapi whois %d: %s", resp.StatusCode, msg)
	}
	return parseWhoIsNode(body)
}

func whoIsCLI(ctx context.Context, addr string) (string, error) {
	out, err := exec.CommandContext(ctx, "tailscale", "whois", "--json", addr).Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			if msg := strings.TrimSpace(string(ee.Stderr)); msg != "" {
				return "", fmt.Errorf("tailscale whois: %s", msg)
			}
		}
		return "", fmt.Errorf("tailscale whois: %w", err)
	}
	return parseWhoIsNode(out)
}

func parseWhoIsNode(raw []byte) (string, error) {
	var res struct {
		Node *struct {
			ComputedName string `json:"ComputedName"`
			Name         string `json:"Name"`
		} `json:"Node"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return "", fmt.Errorf("decode whois: %w", err)
	}
	if res.Node == nil {
		return "", errors.New("whois returned no node")
	}
	name := strings.TrimSuffix(res.Node.ComputedName, ".")
	if name == "" {
		name = strings.TrimSuffix(res.Node.Name, ".")
	}
	if name == "" {
		return "", errors.New("whois returned empty node name")
	}
	return name, nil
}
