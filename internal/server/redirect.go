package server

import (
	"context"
	"io"
	"log"
	"net"
	"net/http"
	"strings"
	"time"
)

// RedirectToHTTPS answers on port 80, so that typing just the name (http://localtube.local) leads to
// the HTTPS address. It listens only on the home network addresses, following their changes, and
// leaves localhost to any other web server on this computer. Runs until ctx ends.
func (s *Server) RedirectToHTTPS(ctx context.Context) {
	srv := &http.Server{
		Handler:           http.HandlerFunc(s.redirectToHTTPS),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       30 * time.Second,
		ErrorLog:          log.New(io.Discard, "", 0),
	}
	defer srv.Close()
	open, failing := map[string]net.Listener{}, map[string]bool{}
	t := time.NewTicker(10 * time.Second)
	defer t.Stop()
	for {
		now := map[string]bool{}
		for _, a := range LANAddresses() {
			ip := a.IP.String()
			now[ip] = true
			if open[ip] != nil {
				continue
			}
			ln, err := net.Listen("tcp4", net.JoinHostPort(ip, "80"))
			if err != nil {
				if !failing[ip] { // it keeps trying, but says so only once
					failing[ip] = true
					s.log.Warn("http_redirect: port 80 not available", "ip", ip, "err", err)
				}
				continue
			}
			delete(failing, ip)
			open[ip] = ln
			s.log.Info("redirecting http to https", "ip", ip)
			go srv.Serve(ln)
		}
		for ip, ln := range open {
			if !now[ip] {
				ln.Close()
				delete(open, ip)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (s *Server) redirectToHTTPS(w http.ResponseWriter, r *http.Request) {
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	name := s.localName()
	switch {
	case name != "" && (host == name || host == s.cfg.LocalName):
	case net.ParseIP(host).To4() != nil:
		if name != "" {
			host = name // the name keeps working when the IP changes
		}
	default:
		http.Error(w, "unknown host", http.StatusMisdirectedRequest)
		return
	}
	path := r.URL.EscapedPath()
	if !strings.HasPrefix(path, "/") {
		path = "/"
	}
	if r.URL.RawQuery != "" {
		path += "?" + r.URL.RawQuery
	}
	// temporary, so that browsers don't keep it if the setting changes
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Location", "https://"+host+portSuffix(s.cfg.HTTPSAddr, "443")+path)
	w.WriteHeader(http.StatusTemporaryRedirect)
}
