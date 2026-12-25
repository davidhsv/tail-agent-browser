package tunnel

import "context"

// Endpoint describes how remote or local clients reach the exposed HTTP server.
type Endpoint struct {
	Address            string
	BaseURL            string
	CurlPrefix         string
	FallbackCurlPrefix string
}

// Tunnel exposes a local HTTP server address and tears down the exposure on Close.
type Tunnel interface {
	Start(ctx context.Context, localAddr string) (Endpoint, error)
	Close() error
}
