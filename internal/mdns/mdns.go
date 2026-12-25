// Package mdns gives this computer a name on the local network, such as localtube.local, that
// keeps working when its IP address changes. Phones and computers ask the whole network "who is
// localtube.local?" (multicast DNS, RFC 6762) and the Responder answers.
package mdns

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/dns/dnsmessage"
	"golang.org/x/net/ipv4"
)

const (
	port = 5353
	// how long others may remember the answer; short, so a new IP address is noticed soon
	ttl      = 60
	typeNSEC = dnsmessage.Type(47)
	// top bit of the class: in answers, "forget older addresses"; in questions, "answer only to me"
	topBit = 1 << 15
)

var group = net.IPv4(224, 0, 0, 251)

// Address is a network adapter and this computer's IPv4 address on it.
type Address struct {
	Interface net.Interface
	IP        net.IP
}

// Responder answers for one name.
type Responder struct {
	Name      string           // full name, e.g. "localtube.local"
	Addresses func() []Address // current addresses, read again every few seconds
	Log       *slog.Logger

	mu      sync.Mutex
	conns   map[string]*conn // by adapter and address
	mine    map[string]bool  // addresses announced
	warned  bool
	failing map[string]bool
}

type conn struct {
	pc *ipv4.PacketConn
	c  *net.UDPConn
	ip net.IP
}

// Run answers until ctx ends, following changes of network and address.
func (r *Responder) Run(ctx context.Context) {
	r.conns, r.mine, r.failing = map[string]*conn{}, map[string]bool{}, map[string]bool{}
	t := time.NewTicker(10 * time.Second)
	defer t.Stop()
	for {
		r.refresh()
		select {
		case <-ctx.Done():
			r.mu.Lock()
			for _, c := range r.conns {
				c.c.Close()
			}
			r.mu.Unlock()
			return
		case <-t.C:
		}
	}
}

func (r *Responder) refresh() {
	now := map[string]Address{}
	for _, a := range r.Addresses() {
		if ip := a.IP.To4(); ip != nil {
			now[fmt.Sprintf("%d %s", a.Interface.Index, ip)] = Address{a.Interface, ip}
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for key, c := range r.conns {
		if _, ok := now[key]; !ok {
			c.c.Close()
			delete(r.conns, key)
			delete(r.mine, c.ip.String())
		}
	}
	for key, a := range now {
		if r.conns[key] != nil {
			continue
		}
		c, err := listen(a)
		if err != nil {
			if !r.failing[key] {
				r.failing[key] = true
				r.Log.Warn("local name: could not listen", "adapter", a.Interface.Name, "err", err)
			}
			continue
		}
		delete(r.failing, key)
		r.conns[key] = c
		r.mine[a.IP.String()] = true
		r.Log.Info("local name", "name", r.Name, "ip", a.IP, "adapter", a.Interface.Name)
		go r.serve(c)
		go func() { // announce, so whoever knew an older address replaces it
			for range 2 {
				if b, err := r.answer(c.ip); err == nil {
					c.send(b)
				}
				time.Sleep(time.Second)
			}
		}()
	}
}

func listen(a Address) (*conn, error) {
	// Shares the port with other programs that use mDNS (Windows itself, browsers...)
	c, err := net.ListenMulticastUDP("udp4", &a.Interface, &net.UDPAddr{IP: group, Port: port})
	if err != nil {
		return nil, err
	}
	pc := ipv4.NewPacketConn(c)
	pc.SetMulticastTTL(255)
	pc.SetMulticastLoopback(true) // this computer also uses the name
	return &conn{pc: pc, c: c, ip: a.IP}, nil
}

func (c *conn) send(b []byte) {
	c.pc.WriteTo(b, nil, &net.UDPAddr{IP: group, Port: port})
}

func (r *Responder) serve(c *conn) {
	buf := make([]byte, 9000)
	for {
		n, _, from, err := c.pc.ReadFrom(buf)
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				continue
			}
			// closed by refresh, or the adapter went away: refresh opens it again
			r.mu.Lock()
			for key, other := range r.conns {
				if other == c {
					c.c.Close()
					delete(r.conns, key)
				}
			}
			r.mu.Unlock()
			return
		}
		src, ok := from.(*net.UDPAddr)
		if !ok {
			continue
		}
		reply, unicast := r.handle(buf[:n], src, c.ip)
		switch {
		case reply == nil:
		case unicast:
			c.pc.WriteTo(reply, nil, src)
		default:
			c.send(reply)
		}
	}
}

// handle makes the answer to a message (nil = none).
func (r *Responder) handle(msg []byte, src *net.UDPAddr, ip net.IP) (reply []byte, unicast bool) {
	var p dnsmessage.Parser
	h, err := p.Start(msg)
	if err != nil {
		return nil, false
	}
	if h.Response {
		r.checkConflict(&p)
		return nil, false
	}
	for {
		q, err := p.Question()
		if err != nil {
			return nil, false
		}
		if !strings.EqualFold(strings.TrimSuffix(q.Name.String(), "."), r.Name) || q.Class&^topBit != dnsmessage.ClassINET {
			continue
		}
		switch q.Type {
		case dnsmessage.TypeA, dnsmessage.TypeAAAA, dnsmessage.TypeALL:
		default:
			continue
		}
		if src.Port != port {
			// a simple DNS client: a normal answer, only to it
			b, err := r.build(h.ID, &q, q.Type != dnsmessage.TypeAAAA, ip)
			if err != nil {
				return nil, false
			}
			return b, true
		}
		b, err := r.answer(ip)
		if err != nil {
			return nil, false
		}
		return b, false
	}
}

// answer is the multicast answer: the address, and that there is no other kind (IPv6), so that
// nobody waits for it.
func (r *Responder) answer(ip net.IP) ([]byte, error) { return r.build(0, nil, true, ip) }

func (r *Responder) build(id uint16, legacy *dnsmessage.Question, withA bool, ip net.IP) ([]byte, error) {
	name, err := dnsmessage.NewName(r.Name + ".")
	if err != nil {
		return nil, err
	}
	b := dnsmessage.NewBuilder(nil, dnsmessage.Header{ID: id, Response: true, Authoritative: true})
	head := dnsmessage.ResourceHeader{Name: name, Class: dnsmessage.ClassINET | topBit, TTL: ttl}
	if legacy != nil {
		head.Class, head.TTL = dnsmessage.ClassINET, 10
		q := *legacy
		q.Class &^= topBit
		if err := b.StartQuestions(); err != nil {
			return nil, err
		}
		if err := b.Question(q); err != nil {
			return nil, err
		}
	}
	if err := b.StartAnswers(); err != nil {
		return nil, err
	}
	if withA {
		if err := b.AResource(head, dnsmessage.AResource{A: [4]byte(ip.To4())}); err != nil {
			return nil, err
		}
	}
	if legacy == nil {
		// NSEC: next name (itself) and the bitmap of the types that exist (only A)
		var data []byte
		for _, label := range strings.Split(r.Name, ".") {
			data = append(append(data, byte(len(label))), label...)
		}
		data = append(data, 0, 0, 1, 0x40)
		if err := b.UnknownResource(head, dnsmessage.UnknownResource{Type: typeNSEC, Data: data}); err != nil {
			return nil, err
		}
	}
	return b.Finish()
}

// checkConflict warns, once, when another device answers for the same name.
func (r *Responder) checkConflict(p *dnsmessage.Parser) {
	if p.SkipAllQuestions() != nil {
		return
	}
	for {
		h, err := p.AnswerHeader()
		if err != nil {
			return
		}
		if h.Type != dnsmessage.TypeA || !strings.EqualFold(strings.TrimSuffix(h.Name.String(), "."), r.Name) {
			if p.SkipAnswer() != nil {
				return
			}
			continue
		}
		a, err := p.AResource()
		if err != nil {
			return
		}
		ip := net.IP(a.A[:]).String()
		r.mu.Lock()
		if !r.mine[ip] && !r.warned && h.TTL > 0 {
			r.warned = true
			r.Log.Warn("local name: another device uses the same name; set another one in local_name", "name", r.Name, "ip", ip)
		}
		r.mu.Unlock()
	}
}
