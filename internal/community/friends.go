package community

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
)

var extraBlockedPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),     // RFC 1122 "this network"
	netip.MustParsePrefix("100.64.0.0/10"), // RFC 6598 CGNAT / shared address space
	netip.MustParsePrefix("192.0.0.0/24"),  // RFC 6890 IETF protocol assignments
	netip.MustParsePrefix("198.18.0.0/15"), // RFC 2544 benchmarking
	netip.MustParsePrefix("240.0.0.0/4"),   // RFC 1112 reserved / broadcast
	netip.MustParsePrefix("100::/64"),      // RFC 6666 IPv6 discard
	netip.MustParsePrefix("fc00::/7"),      // RFC 4193 IPv6 unique local
}

func isBlockedHostName(host string) bool {
	h := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	return h == "" ||
		h == "localhost" ||
		strings.HasSuffix(h, ".localhost") ||
		strings.HasSuffix(h, ".local") ||
		strings.HasSuffix(h, ".internal") ||
		strings.HasSuffix(h, ".home.arpa")
}

func isBlockedAddr(addr netip.Addr) bool {
	if !addr.IsValid() {
		return true
	}
	a := addr.Unmap()
	if a.IsLoopback() ||
		a.IsPrivate() ||
		a.IsLinkLocalUnicast() ||
		a.IsLinkLocalMulticast() ||
		a.IsInterfaceLocalMulticast() ||
		a.IsMulticast() ||
		a.IsUnspecified() {
		return true
	}
	for _, p := range extraBlockedPrefixes {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

func isBlockedIP(ip net.IP) bool {
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return true
	}
	return isBlockedAddr(addr)
}

// ValidatePublicURL verifies http/https URLs and blocks loopback/private network SSRF targets unless allowPrivate is set.
func ValidatePublicURL(raw string, allowPrivate bool) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return nil, fmt.Errorf("URL must be valid http/https")
	}
	if allowPrivate {
		return u, nil
	}
	host := strings.ToLower(u.Hostname())
	if isBlockedHostName(host) {
		return nil, fmt.Errorf("local host %q is not allowed", host)
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		if isBlockedAddr(addr) {
			return nil, fmt.Errorf("private IP %s is not allowed", addr.Unmap())
		}
		return u, nil
	}
	ips, err := net.LookupIP(host)
	if err == nil {
		for _, ip := range ips {
			if isBlockedIP(ip) {
				return nil, fmt.Errorf("resolved private IP %s is not allowed", ip)
			}
		}
	}
	return u, nil
}

// ValidateOptionalPublicURL allows an empty string or validates a non-empty http/https URL via ValidatePublicURL.
func ValidateOptionalPublicURL(raw string, allowPrivate bool) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	if _, err := ValidatePublicURL(trimmed, allowPrivate); err != nil {
		return "", err
	}
	return trimmed, nil
}

// NewSafeHTTPClient builds an outbound HTTP client that refuses HTTP redirects and validates
// resolved IP addresses immediately before TCP dial (preventing redirect SSRF and DNS rebinding).
func NewSafeHTTPClient(timeout time.Duration, allowPrivate bool) *http.Client {
	if timeout <= 0 {
		timeout = 8 * time.Second
	}
	dialer := &net.Dialer{
		Timeout:   min(timeout, 5*time.Second),
		KeepAlive: 30 * time.Second,
	}
	transport := &http.Transport{
		Proxy:                 nil,
		MaxIdleConns:          16,
		IdleConnTimeout:       30 * time.Second,
		TLSHandshakeTimeout:   min(timeout, 5*time.Second),
		ExpectContinueTimeout: 1 * time.Second,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, fmt.Errorf("invalid dial address %q: %w", addr, err)
			}
			if allowPrivate {
				return dialer.DialContext(ctx, network, addr)
			}
			if isBlockedHostName(host) {
				return nil, fmt.Errorf("blocked local host %q", host)
			}
			if parsed, err := netip.ParseAddr(host); err == nil {
				if isBlockedAddr(parsed) {
					return nil, fmt.Errorf("blocked private IP %s", parsed.Unmap())
				}
				return dialer.DialContext(ctx, network, net.JoinHostPort(parsed.Unmap().String(), port))
			}

			resolved, err := net.DefaultResolver.LookupIPAddr(ctx, host)
			if err != nil {
				return nil, fmt.Errorf("resolve host %q: %w", host, err)
			}
			if len(resolved) == 0 {
				return nil, fmt.Errorf("host %q resolved to no IP addresses", host)
			}
			verified := make([]netip.Addr, 0, len(resolved))
			for _, ipAddr := range resolved {
				parsed, ok := netip.AddrFromSlice(ipAddr.IP)
				if !ok || isBlockedAddr(parsed) {
					return nil, fmt.Errorf("host %q resolved to blocked IP %s", host, ipAddr.IP)
				}
				verified = append(verified, parsed.Unmap())
			}

			var lastErr error
			for _, ip := range verified {
				conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
				if dialErr == nil {
					return conn, nil
				}
				lastErr = dialErr
			}
			return nil, lastErr
		},
	}

	return &http.Client{
		Timeout:   timeout,
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}
