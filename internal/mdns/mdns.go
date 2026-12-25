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
	"golang.org/x/net/ipv6"
)

const (
	port = 5353
	// how long others may remember the answer, in seconds; a new address replaces it at once
	ttl      = 120
	typeNSEC = dnsmessage.Type(47)
	// top bit of the class: in answers, "forget older addresses"; in questions, "answer only to me"
	topBit = 1 << 15
)

var (
	group4 = net.IPv4(224, 0, 0, 251)
	group6 = net.ParseIP("ff02::fb")
)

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
	c     *net.UDPConn
	group *net.UDPAddr
	ip    net.IP // the address to answer with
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
			key := fmt.Sprintf("%d %s", a.Interface.Index, ip)
			now[key] = Address{a.Interface, ip}
			now[key+v6] = now[key]
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for key, c := range r.conns {
		if _, ok := now[key]; !ok {
			c.c.Close()
			delete(r.conns, key)
		}
	}
	clear(r.mine)
	for key, a := range now {
		r.mine[a.IP.String()] = true
		if c := r.conns[key]; c != nil {
			// Say it again from time to time: Wi-Fi loses part of the questions (sent to everyone,
			// without confirmation), and this also answers whoever is still waiting.
			if b, err := r.answer(c.ip); err == nil {
				c.send(b)
			}
			continue
		}
		c, err := listen(a, strings.HasSuffix(key, v6))
		if err != nil && strings.HasSuffix(key, v6) {
			continue // IPv6 is a second way to ask: many networks don't have it
		}
		if err != nil {
			if !r.failing[key] {
				r.failing[key] = true
				r.Log.Warn("local name: could not listen", "adapter", a.Interface.Name, "err", err)
			}
			continue
		}
		delete(r.failing, key)
		r.conns[key] = c
		if !strings.HasSuffix(key, v6) {
			r.Log.Info("local name", "name", r.Name, "ip", a.IP, "adapter", a.Interface.Name)
		}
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

// v6 ends the key of the connections where questions come over IPv6. The answer is the same (the
// IPv4 address): some devices ask only one way.
const v6 = " v6"

func listen(a Address, overV6 bool) (*conn, error) {
	// Shares the port with other programs that use mDNS (Windows itself, browsers...)
	if overV6 {
		g := &net.UDPAddr{IP: group6, Port: port, Zone: a.Interface.Name}
		// without the zone: Windows refuses to listen on it
		c, err := net.ListenMulticastUDP("udp6", &a.Interface, &net.UDPAddr{IP: group6, Port: port})
		if err != nil {
			return nil, err
		}
		pc := ipv6.NewPacketConn(c)
		pc.SetMulticastHopLimit(255)
		pc.SetHopLimit(255)
		pc.SetMulticastLoopback(true)
		return &conn{c: c, group: g, ip: a.IP}, nil
	}
	g := &net.UDPAddr{IP: group4, Port: port}
	c, err := net.ListenMulticastUDP("udp4", &a.Interface, g)
	if err != nil {
		return nil, err
	}
	pc := ipv4.NewPacketConn(c)
	pc.SetMulticastTTL(255)
	pc.SetTTL(255)
	pc.SetMulticastLoopback(true) // this computer also uses the name
	return &conn{c: c, group: g, ip: a.IP}, nil
}

func (c *conn) send(b []byte) { c.c.WriteToUDP(b, c.group) }

func (r *Responder) serve(c *conn) {
	buf := make([]byte, 9000)
	for {
		n, src, err := c.c.ReadFromUDP(buf)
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
		toAll, toOne := r.handle(buf[:n], src, c.ip)
		if toOne != nil {
			c.c.WriteToUDP(toOne, src)
		}
		if toAll != nil {
			c.send(toAll)
		}
	}
}

// handle makes the answers to a message: to the whole network and to who asked (nil = none).
func (r *Responder) handle(msg []byte, src *net.UDPAddr, ip net.IP) (toAll, toOne []byte) {
	var p dnsmessage.Parser
	h, err := p.Start(msg)
	if err != nil {
		return nil, nil
	}
	if h.Response {
		r.checkConflict(&p)
		return nil, nil
	}
	for {
		q, err := p.Question()
		if err != nil {
			return nil, nil
		}
		if !strings.EqualFold(strings.TrimSuffix(q.Name.String(), "."), r.Name) || q.Class&^topBit != dnsmessage.ClassINET {
			continue
		}
		// Whatever the type, there is an answer: that only the IPv4 address exists. Safari also asks
		// for HTTPS records (type 65) and could wait for them.
		if src.Port != port {
			// a simple DNS client: a normal answer, only to it
			b, err := r.build(h.ID, &q, q.Type == dnsmessage.TypeA || q.Type == dnsmessage.TypeALL, ip)
			if err != nil {
				return nil, nil
			}
			return nil, b
		}
		b, err := r.answer(ip)
		if err != nil {
			return nil, nil
		}
		if q.Class&topBit != 0 {
			// asked for an answer only to it. Wi-Fi loses multicast more easily, so send both.
			return b, b
		}
		return b, nil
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
