package mdns

import (
	"bytes"
	"io"
	"log/slog"
	"net"
	"strings"
	"testing"

	"golang.org/x/net/dns/dnsmessage"
)

func query(t *testing.T, name string, typ dnsmessage.Type) []byte {
	t.Helper()
	m := dnsmessage.Message{Header: dnsmessage.Header{ID: 7}, Questions: []dnsmessage.Question{
		{Name: dnsmessage.MustNewName("other.local."), Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET},
		{Name: dnsmessage.MustNewName(name), Type: typ, Class: dnsmessage.ClassINET | topBit},
	}}
	b, err := m.Pack()
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestAnswers(t *testing.T) {
	r := &Responder{Name: "localtube.local"}
	ip := net.IPv4(192, 168, 1, 50)
	peer := &net.UDPAddr{IP: net.IPv4(192, 168, 1, 9), Port: port}

	for _, typ := range []dnsmessage.Type{dnsmessage.TypeA, dnsmessage.TypeAAAA, 65} {
		b, one := r.handle(query(t, "LocalTube.local.", typ), peer, ip)
		var m dnsmessage.Message
		if err := m.Unpack(b); err != nil || !bytes.Equal(b, one) { // the question asks for an answer only to it
			t.Fatalf("%v: %v, %d and %d bytes", typ, err, len(b), len(one))
		}
		if !m.Response || m.ID != 0 || len(m.Questions) != 0 || len(m.Answers) != 2 {
			t.Fatalf("%v: %+v", typ, m)
		}
		a, ok := m.Answers[0].Body.(*dnsmessage.AResource)
		if !ok || a.A != [4]byte{192, 168, 1, 50} || m.Answers[1].Header.Type != typeNSEC {
			t.Errorf("%v: %+v", typ, m.Answers)
		}
	}

	// a plain DNS client gets its question and id back
	all, b := r.handle(query(t, "localtube.local.", dnsmessage.TypeA), &net.UDPAddr{IP: peer.IP, Port: 40000}, ip)
	var m dnsmessage.Message
	if err := m.Unpack(b); err != nil || all != nil || m.ID != 7 || len(m.Questions) != 1 || len(m.Answers) != 1 || m.Answers[0].Header.Class != dnsmessage.ClassINET {
		t.Errorf("%v %v %+v", err, all, m)
	}

	for _, name := range []string{"localtube.", "x.localtube.local.", "printer.local."} {
		if b, _ := r.handle(query(t, name, dnsmessage.TypeA), peer, ip); b != nil {
			t.Errorf("answered for %s", name)
		}
	}
	if b, _ := r.handle([]byte("garbage"), peer, ip); b != nil {
		t.Error("answered garbage")
	}
}

func TestConflict(t *testing.T) {
	var out strings.Builder
	r := &Responder{Name: "localtube.local", mine: map[string]bool{"192.168.1.50": true}, Log: slog.New(slog.NewTextHandler(io.Writer(&out), nil))}
	peer := &net.UDPAddr{IP: net.IPv4(192, 168, 1, 9), Port: port}
	own, _ := r.answer(net.IPv4(192, 168, 1, 50))
	r.handle(own, peer, nil)
	if out.Len() > 0 {
		t.Errorf("warned about itself: %s", out.String())
	}
	other, _ := r.answer(net.IPv4(192, 168, 1, 77))
	r.handle(other, peer, nil)
	r.handle(other, peer, nil)
	if n := strings.Count(out.String(), "another device"); n != 1 {
		t.Errorf("%d warnings: %s", n, out.String())
	}
}
