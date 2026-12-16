package security

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
)

var (
	ErrInvalidScheme = errors.New("URL scheme must be http or https")
	ErrMissingHost   = errors.New("URL host is required")
	ErrBlockedHost   = errors.New("target host or IP address is blocked")
)

// ValidateHTTPURL validates that raw is an http/https URL whose host (when an IP
// literal) is permitted under the SSRF policy. Link-local/metadata/unspecified/
// multicast addresses are always rejected; loopback and RFC1918/ULA private
// ranges are rejected unless allowPrivate is true (for admin-configured local
// services like Ollama or self-hosted MyBooks).
func ValidateHTTPURL(raw string, allowPrivate bool) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return nil, fmt.Errorf("invalid URL: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, ErrInvalidScheme
	}
	host := u.Hostname()
	if host == "" {
		return nil, ErrMissingHost
	}
	if !allowPrivate && strings.EqualFold(host, "localhost") {
		return nil, ErrBlockedHost
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		if !IsAllowedAddr(addr.Unmap(), allowPrivate) {
			return nil, ErrBlockedHost
		}
	}
	return u, nil
}

// IsAllowedAddr checks whether an IP address is safe to dial.
func IsAllowedAddr(addr netip.Addr, allowPrivate bool) bool {
	if !addr.IsValid() {
		return false
	}
	addr = addr.Unmap()
	if addr.IsUnspecified() || addr.IsMulticast() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() {
		return false
	}
	// Explicitly reject AWS/GCP/Azure/Alibaba instance metadata range (169.254.0.0/16)
	// and IPv4 0.0.0.0/8 ("this network").
	if addr.Is4() {
		b := addr.As4()
		if b[0] == 0 || (b[0] == 169 && b[1] == 254) {
			return false
		}
	}
	if !allowPrivate {
		if addr.IsLoopback() || addr.IsPrivate() {
			return false
		}
	}
	return true
}

// NewSafeHTTPClient returns an *http.Client that enforces IsAllowedAddr on the
// resolved IP at dial time (defeating DNS rebinding) and validates redirect
// targets with ValidateHTTPURL.
func NewSafeHTTPClient(timeout time.Duration, allowPrivate bool) *http.Client {
	dialer := &net.Dialer{
		Timeout:   timeout,
		KeepAlive: 30 * time.Second,
	}
	transport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          16,
		IdleConnTimeout:       30 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			if ip, err := netip.ParseAddr(host); err == nil {
				if !IsAllowedAddr(ip, allowPrivate) {
					return nil, ErrBlockedHost
				}
				return dialer.DialContext(ctx, network, net.JoinHostPort(ip.Unmap().String(), port))
			}
			if !allowPrivate && strings.EqualFold(host, "localhost") {
				return nil, ErrBlockedHost
			}
			ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
			if err != nil {
				return nil, err
			}
			var allowed []string
			for _, ipAddr := range ips {
				parsed, ok := netip.AddrFromSlice(ipAddr.IP)
				if !ok {
					continue
				}
				if !IsAllowedAddr(parsed, allowPrivate) {
					return nil, ErrBlockedHost
				}
				allowed = append(allowed, parsed.Unmap().String())
			}
			if len(allowed) == 0 {
				return nil, ErrBlockedHost
			}
			var lastErr error
			for _, ipStr := range allowed {
				conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ipStr, port))
				if err == nil {
					return conn, nil
				}
				lastErr = err
			}
			return nil, lastErr
		},
	}

	return &http.Client{
		Timeout:   timeout,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("stopped after 10 redirects")
			}
			if _, err := ValidateHTTPURL(req.URL.String(), allowPrivate); err != nil {
				return err
			}
			return nil
		},
	}
}
