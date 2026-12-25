// Package localtls gives LocalTube an HTTPS address inside the home network.
//
// Phones only let a page use the camera on HTTPS, and no public authority signs certificates for
// addresses like 192.168.0.10. So LocalTube creates its own certificate authority, once, and
// signs certificates for whatever local address it is reached at (the address may change with
// the network). Browsers show a warning until the authority is installed on the device.
//
// The authority can only sign for local addresses and names (name constraints), so its key would
// be useless to impersonate websites, even if it were stolen.
package localtls

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// LocalSuffixes are the domain endings used inside home networks.
var LocalSuffixes = []string{"local", "lan", "home", "internal", "localhost", "home.arpa"}

const (
	leafLife = 397 * 24 * time.Hour // iPhones refuse certificates that last too long
	renewAt  = 30 * 24 * time.Hour
)

// Authority signs the certificates.
type Authority struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey

	mu     sync.Mutex
	leaves map[string]*tls.Certificate
}

// Load reads the authority from dir, or creates it. host is a one-word name (such as
// "localtube") that it must also be able to sign for; an authority made without it is replaced.
func Load(dir, name, host string) (*Authority, error) {
	certFile, keyFile := filepath.Join(dir, "ca.crt"), filepath.Join(dir, "ca.key")
	pair, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err == nil && host != "" {
		if c, perr := x509.ParseCertificate(pair.Certificate[0]); perr == nil && !slices.Contains(c.PermittedDNSDomains, host) {
			// what it may sign for is fixed when it is created: keep the old one aside and start again
			for _, f := range []string{certFile, keyFile} {
				if err := os.Rename(f, f+".old"); err != nil {
					return nil, err
				}
			}
			err = os.ErrNotExist
		}
	}
	if errors.Is(err, os.ErrNotExist) {
		if err := create(dir, name, host, certFile, keyFile); err != nil {
			return nil, fmt.Errorf("create the local certificate: %w", err)
		}
		pair, err = tls.LoadX509KeyPair(certFile, keyFile)
	}
	if err != nil {
		return nil, fmt.Errorf("local certificate (delete %s to make a new one): %w", dir, err)
	}
	cert, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return nil, err
	}
	key, ok := pair.PrivateKey.(*ecdsa.PrivateKey)
	if !ok {
		return nil, errors.New("local certificate: unexpected key type")
	}
	return &Authority{cert: cert, key: key, leaves: map[string]*tls.Certificate{}}, nil
}

func create(dir, name, local, certFile, keyFile string) error {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	serial, err := newSerial()
	if err != nil {
		return err
	}
	host, _ := os.Hostname()
	cn := name + " (local)"
	if host != "" {
		cn = name + " (" + host + ")"
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: cn, Organization: []string{name}},
		NotBefore:    now.Add(-24 * time.Hour), NotAfter: now.AddDate(10, 0, 0),
		KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		IsCA:     true, BasicConstraintsValid: true, MaxPathLenZero: true,
		PermittedDNSDomainsCritical: true,
		PermittedDNSDomains:         LocalSuffixes,
	}
	if host = strings.ToLower(host); host != "" && !strings.Contains(host, ".") {
		tmpl.PermittedDNSDomains = append([]string{host}, LocalSuffixes...)
	}
	if local != "" && !slices.Contains(tmpl.PermittedDNSDomains, local) {
		tmpl.PermittedDNSDomains = append([]string{local}, tmpl.PermittedDNSDomains...)
	}
	for _, c := range []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "169.254.0.0/16", "127.0.0.0/8", "::1/128", "fc00::/7", "fe80::/10"} {
		_, n, _ := net.ParseCIDR(c)
		tmpl.PermittedIPRanges = append(tmpl.PermittedIPRanges, n)
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
	if err != nil {
		return err
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		return err
	}
	return os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644)
}

// Certificate is the authority's public certificate (DER), to install on phones.
func (a *Authority) Certificate() []byte { return a.cert.Raw }

// Config is the TLS configuration of the HTTPS address. names are extra addresses the
// certificates are valid for (those LocalTube can't see, such as the computer's when it runs
// in a container).
func (a *Authority) Config(names ...string) *tls.Config {
	return &tls.Config{
		MinVersion: tls.VersionTLS12,
		GetCertificate: func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
			hosts := append([]string{}, names...)
			if hello.ServerName != "" {
				hosts = append(hosts, hello.ServerName)
			}
			// browsers don't say which IP address they opened: it is the one they connected to
			if hello.Conn != nil {
				if h, _, err := net.SplitHostPort(hello.Conn.LocalAddr().String()); err == nil {
					hosts = append(hosts, h)
				}
			}
			return a.leaf(hosts)
		},
	}
}

func (a *Authority) leaf(hosts []string) (*tls.Certificate, error) {
	var ips []net.IP
	var dns []string
	seen := map[string]bool{}
	for _, h := range hosts {
		h, _, _ = strings.Cut(strings.ToLower(strings.Trim(h, "[]")), "%")
		if h == "" || seen[h] {
			continue
		}
		seen[h] = true
		if ip := net.ParseIP(h); ip != nil {
			if a.allowsIP(ip) {
				ips = append(ips, ip)
			}
		} else if a.allowsName(h) {
			dns = append(dns, h)
		}
	}
	if len(ips)+len(dns) == 0 {
		dns = []string{"localhost"}
	}
	id := fmt.Sprint(ips, dns)

	a.mu.Lock()
	defer a.mu.Unlock()
	if c := a.leaves[id]; c != nil && time.Until(c.Leaf.NotAfter) > renewAt {
		return c, nil
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	serial, err := newSerial()
	if err != nil {
		return nil, err
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber: serial, Subject: pkix.Name{CommonName: "LocalTube server"}, // not an address: some clients would check it against the constraints
		NotBefore: now.Add(-24 * time.Hour), NotAfter: now.Add(leafLife),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true, IPAddresses: ips, DNSNames: dns,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, a.cert, key.Public(), a.key)
	if err != nil {
		return nil, err
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	c := &tls.Certificate{Certificate: [][]byte{der, a.cert.Raw}, PrivateKey: key, Leaf: leaf}
	if len(a.leaves) > 100 { // names come from the client: don't keep them without limit
		a.leaves = map[string]*tls.Certificate{}
	}
	a.leaves[id] = c
	return c, nil
}

func (a *Authority) allowsIP(ip net.IP) bool {
	for _, n := range a.cert.PermittedIPRanges {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

func (a *Authority) allowsName(name string) bool {
	for _, d := range a.cert.PermittedDNSDomains {
		if name == d || strings.HasSuffix(name, "."+d) {
			return true
		}
	}
	return false
}

func newSerial() (*big.Int, error) {
	return rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
}
