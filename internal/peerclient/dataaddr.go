package peerclient

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/netip"
	"time"
)

// DataAddrFromSocket queries a local tailscaled unix socket's LocalAPI
// (GET /localapi/v0/status) and returns Self.TailscaleIPs' first IPv4 address.
// Returns "" on any error or when no IPv4 address is reported.
func DataAddrFromSocket(ctx context.Context, socket string) string {
	if socket == "" {
		return ""
	}
	tctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	hc := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", socket)
			},
		},
	}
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
