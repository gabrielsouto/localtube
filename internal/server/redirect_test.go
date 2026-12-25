package server

import (
	"net/http/httptest"
	"testing"

	"github.com/gabrielsouto/localtube/internal/config"
)

func TestRedirectToHTTPS(t *testing.T) {
	was := InContainer
	InContainer = false
	defer func() { InContainer = was }()
	for _, c := range []struct{ https, target, want string }{
		{":443", "http://localtube.local/", "https://localtube.local/"},
		{":443", "http://LocalTube/v/a%20b?t=1", "https://localtube/v/a%20b?t=1"},
		{":8443", "http://192.168.0.10/", "https://localtube.local:8443/"},
		{":443", "http://localtube.local//example.com", "https://localtube.local//example.com"},
		{":443", "http://example.com/", ""},
	} {
		s := &Server{cfg: &config.Config{HTTPSAddr: c.https, LocalName: "localtube"}}
		w := httptest.NewRecorder()
		s.redirectToHTTPS(w, httptest.NewRequest("GET", c.target, nil))
		if got := w.Header().Get("Location"); got != c.want {
			t.Errorf("%s: got %q, want %q", c.target, got, c.want)
		}
	}
}
