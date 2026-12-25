package localtls

import (
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"testing"
)

func TestCertificates(t *testing.T) {
	dir := t.TempDir()
	a, err := Load(dir, "LocalTube", "localtube")
	if err != nil {
		t.Fatal(err)
	}
	again, err := Load(dir, "LocalTube", "localtube")
	if err != nil || string(again.Certificate()) != string(a.Certificate()) {
		t.Fatalf("the authority was not kept: %v", err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(a.cert)

	for _, host := range []string{"192.168.0.10", "10.1.2.3", "::1", "casa.local", "localtube", "localtube.local", "localhost"} {
		c, err := a.leaf([]string{host, "127.0.0.1"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.Leaf.Verify(x509.VerifyOptions{Roots: roots, DNSName: host}); err != nil {
			t.Errorf("%s: %v", host, err)
		}
	}
	// nothing outside the home network
	c, err := a.leaf([]string{"example.com", "8.8.8.8"})
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Leaf.IPAddresses) != 0 || len(c.Leaf.DNSNames) != 1 || c.Leaf.DNSNames[0] != "localhost" {
		t.Errorf("signed for a public address: %v %v", c.Leaf.IPAddresses, c.Leaf.DNSNames)
	}
}

func TestServe(t *testing.T) {
	a, err := Load(t.TempDir(), "LocalTube", "")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{TLSConfig: a.Config(), Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "ok") })}
	defer srv.Close()
	secure, _ := net.Listen("tcp", "127.0.0.1:0")
	go srv.ServeTLS(secure, "", "")
	roots := x509.NewCertPool()
	roots.AddCert(a.cert)
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots}, ForceAttemptHTTP2: true}}
	_, port, _ := net.SplitHostPort(secure.Addr().String())
	for _, u := range []string{"https://" + secure.Addr().String(), "https://localhost:" + port} {
		res, err := client.Get(u)
		if err != nil {
			t.Fatalf("%s: %v", u, err)
		}
		res.Body.Close()
	}
}

func TestAuthorityLearnsName(t *testing.T) {
	dir := t.TempDir()
	old, err := Load(dir, "LocalTube", "")
	if err != nil {
		t.Fatal(err)
	}
	if old.allowsName("localtube") {
		t.Fatal("already allows the name")
	}
	a, err := Load(dir, "LocalTube", "localtube")
	if err != nil {
		t.Fatal(err)
	}
	if !a.allowsName("localtube") || a.allowsName("example.com") {
		t.Errorf("allows %v", a.cert.PermittedDNSDomains)
	}
}
