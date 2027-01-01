package httpclient

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestIPv4DialAlwaysDialsTCP4(t *testing.T) {
	var got []string
	dial := ipv4Dial(func(_ context.Context, network, address string) (net.Conn, error) {
		got = append(got, network+" "+address)
		return nil, errors.New("stop")
	})

	for _, network := range []string{"tcp", "tcp6", "tcp4"} {
		_, _ = dial(context.Background(), network, "api.example.test:443")
	}

	for _, call := range got {
		if call != "tcp4 api.example.test:443" {
			t.Fatalf("dialed %q, want tcp4 only (all calls: %v)", call, got)
		}
	}
	if len(got) != 3 {
		t.Fatalf("calls = %v", got)
	}
}

func TestIPv4ClientReachesAnIPv4Server(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	defer server.Close()

	resp, err := NewIPv4ControlPlaneClient(5 * time.Second).Get(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("status = %d", resp.StatusCode)
	}
}
