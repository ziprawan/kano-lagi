package platform

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"time"
)

// UserAgent is the default desktop browser UA sent to upstream web services.
const UserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/137.0.0.0 Safari/537.36"

// ErrBlockedAddress is returned when a user-supplied URL resolves to a private,
// loopback, link-local, multicast, or unspecified IP address.
var ErrBlockedAddress = errors.New("alamat IP tujuan diblokir demi keamanan")

// ErrResponseTooLarge is returned by ReadLimited when an HTTP body exceeds the cap.
var ErrResponseTooLarge = errors.New("ukuran respons melebihi batas")

var cgnatPrefix = netip.MustParsePrefix("100.64.0.0/10")

// NewHTTPClient builds a pooled HTTP client with sensible dial and TLS timeouts.
func NewHTTPClient(timeout time.Duration) *http.Client {
	transport := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          32,
		MaxIdleConnsPerHost:   8,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
	return &http.Client{
		Transport: transport,
		Timeout:   timeout,
	}
}

// NewSafeHTTPClient returns an HTTP client suitable for user-supplied URLs
// (such as .redirect). It validates every resolved IP at dial time to prevent
// SSRF and DNS rebinding, and does not follow redirects automatically.
func NewSafeHTTPClient(timeout time.Duration) *http.Client {
	dialer := &net.Dialer{
		Timeout:   10 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
			if err != nil {
				return nil, err
			}
			if len(ips) == 0 {
				return nil, fmt.Errorf("tidak ada alamat IP untuk host %q", host)
			}

			// Validate every returned IP before dialing the first allowed address
			// so a dual-record DNS response cannot sneak a private IP through.
			var allowed netip.Addr
			for _, ipAddr := range ips {
				parsed, ok := netip.AddrFromSlice(ipAddr.IP)
				if !ok {
					return nil, ErrBlockedAddress
				}
				parsed = parsed.Unmap()
				if isBlockedIP(parsed) {
					return nil, ErrBlockedAddress
				}
				if !allowed.IsValid() {
					allowed = parsed
				}
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(allowed.String(), port))
		},
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		DisableKeepAlives:     true,
	}

	return &http.Client{
		Transport: transport,
		Timeout:   timeout,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// ReadLimited reads up to maxBytes from r, returning ErrResponseTooLarge if
// more bytes are present so untrusted responses cannot exhaust memory.
func ReadLimited(r io.Reader, maxBytes int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, ErrResponseTooLarge
	}
	return data, nil
}

func isBlockedIP(ip netip.Addr) bool {
	if !ip.IsValid() {
		return true
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return true
	}
	// Block CGNAT (100.64.0.0/10) as well.
	if ip.Is4() && cgnatPrefix.Contains(ip) {
		return true
	}
	return false
}
