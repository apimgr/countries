package server

import (
	"context"
	"net"
	"net/http"
	"strconv"
	"strings"
)

type originalPeerKey struct{}

var builtInTrustedProxyCIDRs = []string{
	"127.0.0.0/8", "::1/128", "10.0.0.0/8", "172.16.0.0/12",
	"192.168.0.0/16", "fc00::/7", "169.254.0.0/16", "fe80::/10",
}

func buildTrustedProxies(listenAddress string, configured []string) []*net.IPNet {
	networks := make([]*net.IPNet, 0, len(builtInTrustedProxyCIDRs)+len(configured)+1)
	addCIDR := func(value string) {
		_, network, err := net.ParseCIDR(value)
		if err == nil {
			networks = append(networks, network)
		}
	}
	for _, value := range builtInTrustedProxyCIDRs {
		addCIDR(value)
	}
	if ip := parseListenIP(listenAddress); ip != nil {
		if ipv4 := ip.To4(); ipv4 != nil {
			addCIDR(ipv4.Mask(net.CIDRMask(24, 32)).String() + "/24")
		} else {
			addCIDR(ip.Mask(net.CIDRMask(64, 128)).String() + "/64")
		}
	}
	for _, value := range configured {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if strings.Contains(value, "/") {
			addCIDR(value)
			continue
		}
		if ip := net.ParseIP(value); ip != nil {
			if ipv4 := ip.To4(); ipv4 != nil {
				addCIDR(ipv4.String() + "/32")
			} else {
				addCIDR(ip.String() + "/128")
			}
			continue
		}
	}
	return networks
}

func parseListenIP(address string) net.IP {
	address = strings.TrimSpace(address)
	if host, _, err := net.SplitHostPort(address); err == nil {
		address = host
	}
	address = strings.Trim(address, "[]")
	if address == "" || address == "0.0.0.0" || address == "::" {
		return nil
	}
	return net.ParseIP(address)
}

func (s *Server) isTrustedPeer(r *http.Request) bool {
	peer := r.RemoteAddr
	if original, ok := r.Context().Value(originalPeerKey{}).(string); ok {
		peer = original
	}
	if host, _, err := net.SplitHostPort(peer); err == nil {
		peer = host
	}
	ip := net.ParseIP(peer)
	if ip == nil {
		return false
	}
	for _, network := range s.trustedProxies {
		if network.Contains(ip) {
			return true
		}
	}
	return false
}

func (s *Server) trustedProxyMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		originalPeer := r.RemoteAddr
		r = r.WithContext(context.WithValue(r.Context(), originalPeerKey{}, originalPeer))
		if s.isTrustedPeer(r) {
			if clientIP := clientIPFromHeaders(r, s.config.Server.TrustedProxies.IPHeader, s.trustedProxies); clientIP != "" {
				r.RemoteAddr = clientIP
			}
		}
		next.ServeHTTP(w, r)
	})
}

func clientIPFromHeaders(r *http.Request, configuredHeader string, trusted []*net.IPNet) string {
	headers := []string{configuredHeader}
	if strings.EqualFold(strings.TrimSpace(configuredHeader), "auto") || strings.TrimSpace(configuredHeader) == "" {
		headers = []string{"X-Forwarded-For", "Forwarded", "CF-Connecting-IP", "True-Client-IP", "X-Real-IP", "X-Client-IP"}
	}
	for _, header := range headers {
		values := r.Header.Values(header)
		if len(values) == 0 {
			continue
		}
		if strings.EqualFold(header, "Forwarded") {
			return resolveForwardedClientIP(values, r.RemoteAddr, trusted)
		}
		if strings.EqualFold(header, "X-Forwarded-For") {
			return resolveProxyChain(strings.Join(values, ","), r.RemoteAddr, trusted)
		}
		if len(values) != 1 {
			return ""
		}
		return normalizedProxyIP(values[0])
	}
	return ""
}

func resolveForwardedClientIP(values []string, peer string, trusted []*net.IPNet) string {
	var hops []string
	for _, value := range values {
		for _, element := range splitForwardedElements(value) {
			for _, parameter := range strings.Split(element, ";") {
				name, value, ok := strings.Cut(strings.TrimSpace(parameter), "=")
				if ok && strings.EqualFold(strings.TrimSpace(name), "for") {
					hops = append(hops, strings.TrimSpace(value))
					break
				}
			}
		}
	}
	return resolveProxyHops(hops, peer, trusted)
}

func splitForwardedElements(value string) []string {
	var elements []string
	start := 0
	quoted, escaped := false, false
	for index, char := range value {
		if escaped {
			escaped = false
			continue
		}
		if quoted && char == '\\' {
			escaped = true
			continue
		}
		if char == '"' {
			quoted = !quoted
			continue
		}
		if char == ',' && !quoted {
			elements = append(elements, value[start:index])
			start = index + 1
		}
	}
	return append(elements, value[start:])
}

func resolveProxyChain(value, peer string, trusted []*net.IPNet) string {
	hops := strings.Split(value, ",")
	return resolveProxyHops(hops, peer, trusted)
}

func resolveProxyHops(hops []string, peer string, trusted []*net.IPNet) string {
	if len(hops) > 32 {
		hops = hops[len(hops)-32:]
	}
	nearest := normalizedProxyIP(peer)
	for index := len(hops) - 1; index >= 0; index-- {
		ip := normalizedProxyIP(hops[index])
		if ip == "" {
			return nearest
		}
		if proxyIPTrusted(ip, trusted) {
			nearest = ip
			continue
		}
		return ip
	}
	if len(hops) > 0 {
		return normalizedProxyIP(hops[0])
	}
	return nearest
}

func normalizedProxyIP(value string) string {
	value = strings.TrimSpace(value)
	if unquoted, err := strconv.Unquote(value); err == nil {
		value = unquoted
	}
	if host, _, err := net.SplitHostPort(value); err == nil {
		value = host
	}
	value = strings.Trim(value, "[]")
	if zone := strings.LastIndexByte(value, '%'); zone >= 0 {
		value = value[:zone]
	}
	ip := net.ParseIP(value)
	if ip == nil {
		return ""
	}
	if ipv4 := ip.To4(); ipv4 != nil {
		return ipv4.String()
	}
	return ip.String()
}

func proxyIPTrusted(value string, trusted []*net.IPNet) bool {
	ip := net.ParseIP(value)
	if ip == nil {
		return false
	}
	for _, network := range trusted {
		if network.Contains(ip) {
			return true
		}
	}
	return false
}
