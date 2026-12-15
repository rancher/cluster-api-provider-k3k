package controlplane

import (
	"net/url"
	"testing"
)

func TestEndpointFromURL(t *testing.T) {
	tests := []struct {
		name     string
		url      string
		wantHost string
		wantPort int32
	}{
		{
			name:     "NodePort",
			url:      "https://172.18.0.2:31234",
			wantHost: "172.18.0.2",
			wantPort: 31234,
		},
		{
			name:     "default HTTPS port left out by K3k",
			url:      "https://my-cluster.example.com",
			wantHost: "my-cluster.example.com",
			wantPort: 443,
		},
		{
			name:     "IPv6 with a port",
			url:      "https://[fd00::1]:6443",
			wantHost: "fd00::1",
			wantPort: 6443,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			serverURL, err := url.Parse(tt.url)
			if err != nil {
				t.Fatalf("invalid test URL %q: %v", tt.url, err)
			}

			host, port, err := endpointFromURL(serverURL)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if host != tt.wantHost || port != tt.wantPort {
				t.Errorf("got %s:%d, want %s:%d", host, port, tt.wantHost, tt.wantPort)
			}
		})
	}
}
