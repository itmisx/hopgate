package web

import (
	"net"
	"net/http"
	"net/netip"
	"strings"
)

// clientIP is where a request comes from, for people to read.
func clientIP(r *http.Request) string {
	if ip, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return ip
	}
	return r.RemoteAddr
}

// findClient replaces the address of a trusted reverse proxy in front of us
// with that of its client. Only what trusted proxies have added to
// X-Forwarded-For counts, as clients can send that header themselves.
func (s *Server) findClient(r *http.Request) *http.Request {
	at, err := netip.ParseAddr(clientIP(r))
	if err != nil || !s.trusted(at) {
		return r
	}
	client := at
	hops := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
	for i := len(hops) - 1; i >= 0 && s.trusted(client); i-- {
		hop := strings.TrimSpace(hops[i])
		ip, err := netip.ParseAddr(strings.Trim(hop, "[]"))
		if err != nil {
			ap, err := netip.ParseAddrPort(hop) // some add the port
			if err != nil {
				break
			}
			ip = ap.Addr()
		}
		client = ip.Unmap()
	}
	if client == at {
		return r
	}
	r2 := *r
	r2.RemoteAddr = net.JoinHostPort(client.String(), "0")
	return &r2
}

func (s *Server) trusted(ip netip.Addr) bool {
	ip = ip.Unmap().WithZone("")
	for _, p := range s.proxies {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}
