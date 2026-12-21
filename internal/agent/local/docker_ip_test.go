package local

import (
	"net/netip"
	"testing"

	"github.com/moby/moby/api/types/network"
)

func TestContainerIPAddressIsStableAcrossNetworks(t *testing.T) {
	endpoint := func(addr string) *network.EndpointSettings {
		ep := &network.EndpointSettings{}
		if addr != "" {
			ep.IPAddress = netip.MustParseAddr(addr)
		}
		return ep
	}
	cases := []struct {
		name     string
		project  string
		networks func() map[string]*network.EndpointSettings
		want     string
	}{
		{
			name:    "default network wins over a macvlan",
			project: "app",
			networks: func() map[string]*network.EndpointSettings {
				return map[string]*network.EndpointSettings{
					"a_macvlan":   endpoint("192.168.50.7"),
					"app_default": endpoint("10.0.1.2"),
				}
			},
			want: "10.0.1.2",
		},
		{
			name:    "without the default network the smallest name wins",
			project: "app",
			networks: func() map[string]*network.EndpointSettings {
				return map[string]*network.EndpointSettings{
					"overlay": endpoint("10.9.0.4"),
					"back":    endpoint("10.8.0.4"),
				}
			},
			want: "10.8.0.4",
		},
		{
			name:    "a network without an address is skipped",
			project: "app",
			networks: func() map[string]*network.EndpointSettings {
				return map[string]*network.EndpointSettings{
					"app_default": endpoint(""),
					"back":        endpoint("10.8.0.4"),
				}
			},
			want: "10.8.0.4",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Each call builds a fresh map, so Go's randomised iteration order
			// would differ between runs if the choice depended on it.
			for i := range 100 {
				if got := containerIPAddress(tc.project, tc.networks()); got != tc.want {
					t.Fatalf("call %d: containerIPAddress() = %q, want %q", i, got, tc.want)
				}
			}
		})
	}
}
