package httpclient

import (
	"context"
	"net"
	"net/http"
	"time"
)

type dialFunc func(ctx context.Context, network, address string) (net.Conn, error)

func ipv4Dial(inner dialFunc) dialFunc {
	return func(ctx context.Context, _ string, address string) (net.Conn, error) {
		return inner(ctx, "tcp4", address)
	}
}

func NewIPv4ControlPlaneClient(timeout time.Duration) *http.Client {
	base := http.DefaultTransport.(*http.Transport).Clone()
	dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	base.DialContext = ipv4Dial(dialer.DialContext)
	return &http.Client{Transport: newControlPlaneTransport(ControlPlaneConfigFromEnv(), base), Timeout: timeout}
}
