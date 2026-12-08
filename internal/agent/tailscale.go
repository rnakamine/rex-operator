package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"
)

// TailnetName returns a func that reads this node's MagicDNS name from the
// tailscaled LocalAPI socket shared by the Tailscale sidecar.
func TailnetName(socket string) func(context.Context) (string, error) {
	c := &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", socket)
			},
		},
	}
	return func(ctx context.Context) (string, error) {
		// LocalAPI checks the Host header.
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://local-tailscaled.sock/localapi/v0/status?peers=false", nil)
		if err != nil {
			return "", err
		}
		resp, err := c.Do(req)
		if err != nil {
			return "", err
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			return "", fmt.Errorf("tailscaled status: %s", resp.Status)
		}
		var st struct {
			BackendState string `json:"BackendState"`
			Self         struct {
				DNSName string `json:"DNSName"`
			} `json:"Self"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
			return "", err
		}
		if st.BackendState != "Running" {
			return "", fmt.Errorf("tailscale is %s", st.BackendState)
		}
		return strings.TrimSuffix(st.Self.DNSName, "."), nil
	}
}
