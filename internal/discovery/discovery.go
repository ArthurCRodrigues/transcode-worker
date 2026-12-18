// Package discovery finds the orchestrator on the LAN with mDNS / DNS-SD, so
// every worker can use `orchestrator_url: auto` and the NAS can change IP.
//
// The orchestrator (or simply Avahi/Bonjour on the NAS) advertises:
//
//	service type: _transcode-orch._tcp   domain: local.
//	port: the orchestrator HTTP port
//	TXT (optional): path=/prefix  scheme=http|https
//
// See deploy/avahi/transcode-orchestrator.service for a ready-made Avahi file.
//
// How the lookup works: the query is sent from an ephemeral UDP port (never
// 5353, so it cannot clash with avahi-daemon or mDNSResponder already running
// on the machine) to 224.0.0.251:5353 on every up, multicast-capable IPv4
// interface. Per RFC 6762 §6.7 ("legacy unicast"), responders answer a query
// from a port other than 5353 with a unicast reply straight to that port.
// Missing pieces (SRV/TXT for the instance, A for the host) are asked for
// with follow-up queries. The query is repeated a few times within the timeout
// because multicast on Wi-Fi is lossy.
//
// OWNER: agent B. Keep the exported API stable (additions are fine).
package discovery

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/dns/dnsmessage"
	"golang.org/x/net/ipv4"
)

// ServiceType is the DNS-SD service type browsed for.
const ServiceType = "_transcode-orch._tcp"

// ErrNotFound means no orchestrator answered before the timeout.
var ErrNotFound = errors.New("no orchestrator found via mDNS")

// DefaultTimeout is used by Lookup when timeout <= 0.
const DefaultTimeout = 3 * time.Second

const (
	firstResend = 250 * time.Millisecond // then doubled: 0, 250ms, 750ms, 1.75s, ...
	// txtGrace is how long to wait for a TXT record once the address is known.
	// TXT is optional, but if the orchestrator has a path prefix we want it.
	txtGrace   = 300 * time.Millisecond
	maxPacket  = 9000 // RFC 6762 §17
	serviceFQN = ServiceType + ".local."
)

// mdnsGroup is the mDNS IPv4 destination.
var mdnsGroup = &net.UDPAddr{IP: net.IPv4(224, 0, 0, 251), Port: 5353}

// Lookup browses mDNS on all multicast-capable interfaces and returns the
// base URL of the first orchestrator found, e.g. "http://192.168.1.10:8080".
func Lookup(ctx context.Context, timeout time.Duration) (string, error) {
	return lookup(ctx, timeout, mdnsGroup, true)
}

// lookup is Lookup with an injectable destination. With multicast=false the
// queries are sent as plain unicast to dst (tests run a fake responder on
// 127.0.0.1 because multicast in CI containers is unreliable).
func lookup(ctx context.Context, timeout time.Duration, dst *net.UDPAddr, multicast bool) (string, error) {
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	deadline := time.Now().Add(timeout)
	ctxDeadline := false // the caller's deadline is the one that will hit first
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline, ctxDeadline = d, true
	}

	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero, Port: 0})
	if err != nil {
		return "", fmt.Errorf("mdns: open socket: %w", err)
	}
	defer conn.Close()
	// Unblock the read loop as soon as the caller gives up.
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()

	r := newResolver(rand.N[uint16](0xFFFF) + 1)
	s := sender{conn: conn, dst: dst}
	if multicast {
		s.pc = ipv4.NewPacketConn(conn)
		_ = s.pc.SetMulticastTTL(255)
		_ = s.pc.SetMulticastLoopback(true) // find an orchestrator on this same machine
		s.ifaces = multicastInterfaces()
	}

	buf := make([]byte, maxPacket)
	var (
		nextSend    time.Time // zero: send now
		interval    = firstResend
		lastAsked   string
		sentOK      bool
		lastSendErr error
		txtSince    time.Time
	)
	for {
		now := time.Now()
		txtExpired := !txtSince.IsZero() && now.Sub(txtSince) >= txtGrace
		res, questions := r.resolve(txtExpired)
		if res != "" {
			return res, nil
		}
		waitingTXT := len(questions) == 1 && questions[0].Type == dnsmessage.TypeTXT && r.hasAddressFor(questions[0].Name)
		if waitingTXT && txtSince.IsZero() {
			txtSince = now
		}

		if ctx.Err() != nil || !now.Before(deadline) {
			// Out of time. Last chance: the address may be known with only
			// the optional TXT record missing.
			if res, _ := r.resolve(true); res != "" {
				return res, nil
			}
			switch {
			case errors.Is(ctx.Err(), context.Canceled):
				return "", ctx.Err()
			case ctx.Err() != nil || ctxDeadline:
				return "", fmt.Errorf("%w: %w", ErrNotFound, context.DeadlineExceeded)
			case !sentOK && lastSendErr != nil:
				return "", fmt.Errorf("%w (could not send query: %w)", ErrNotFound, lastSendErr)
			}
			return "", ErrNotFound
		}

		// Ask now if it is time to repeat, or if we learned something and
		// need to ask a different question.
		asked := questionsKey(questions)
		if now.After(nextSend) || asked != lastAsked {
			if msg, err := buildQuery(r.id, questions); err == nil {
				if err := s.send(msg); err != nil {
					lastSendErr = err
				} else {
					sentOK = true
				}
			}
			if asked != lastAsked {
				interval = firstResend
			}
			lastAsked = asked
			nextSend = now.Add(interval)
			interval *= 2
		}

		wake := earliest(nextSend, deadline)
		if waitingTXT {
			wake = earliest(wake, txtSince.Add(txtGrace))
		}
		_ = conn.SetReadDeadline(wake)
		n, _, err := conn.ReadFromUDP(buf)
		if err != nil {
			var ne net.Error
			if ctx.Err() == nil && (!errors.As(err, &ne) || !ne.Timeout()) {
				// e.g. Windows reports ICMP port-unreachable as a read error
				// on UDP sockets; don't spin on it.
				time.Sleep(20 * time.Millisecond)
			}
			continue
		}
		r.handle(buf[:n])
	}
}

func earliest(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

// sender writes queries either to the multicast group on every interface or
// as plain unicast.
type sender struct {
	conn   *net.UDPConn
	pc     *ipv4.PacketConn // nil: unicast mode
	ifaces []net.Interface
	dst    *net.UDPAddr
}

func (s sender) send(msg []byte) error {
	if s.pc == nil {
		_, err := s.conn.WriteToUDP(msg, s.dst)
		return err
	}
	var errs []error
	sent := false
	for i := range s.ifaces {
		if err := s.pc.SetMulticastInterface(&s.ifaces[i]); err != nil {
			errs = append(errs, err)
			continue
		}
		if _, err := s.pc.WriteTo(msg, nil, s.dst); err != nil {
			errs = append(errs, err)
			continue
		}
		sent = true
	}
	if !sent {
		// No usable interface list (or all failed): let the routing table pick.
		if _, err := s.conn.WriteToUDP(msg, s.dst); err != nil {
			return errors.Join(append(errs, err)...)
		}
	}
	return nil
}

// multicastInterfaces lists up, multicast-capable interfaces with an IPv4 address.
func multicastInterfaces() []net.Interface {
	all, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var out []net.Interface
	for _, ifi := range all {
		if ifi.Flags&net.FlagUp == 0 || ifi.Flags&net.FlagMulticast == 0 {
			continue
		}
		addrs, err := ifi.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			if ipn, ok := a.(*net.IPNet); ok && ipn.IP.To4() != nil {
				out = append(out, ifi)
				break
			}
		}
	}
	return out
}

// buildQuery encodes a standard query (legacy unicast: non-zero ID, no QU bit).
func buildQuery(id uint16, qs []dnsmessage.Question) ([]byte, error) {
	b := dnsmessage.NewBuilder(make([]byte, 0, 512), dnsmessage.Header{ID: id})
	b.EnableCompression()
	if err := b.StartQuestions(); err != nil {
		return nil, err
	}
	for _, q := range qs {
		if err := b.Question(q); err != nil {
			return nil, err
		}
	}
	return b.Finish()
}

func questionsKey(qs []dnsmessage.Question) string {
	var sb strings.Builder
	for _, q := range qs {
		sb.WriteString(q.Type.String())
		sb.WriteByte(' ')
		sb.WriteString(key(q.Name))
		sb.WriteByte(';')
	}
	return sb.String()
}

type srvRecord struct {
	target dnsmessage.Name
	port   uint16
}

// resolver accumulates records from responses until it can build a URL.
type resolver struct {
	id        uint16
	service   dnsmessage.Name
	instances []dnsmessage.Name // PTR answers, in arrival order
	srv       map[string]srvRecord
	txt       map[string]map[string]string
	addrs     map[string][]net.IP
}

func newResolver(id uint16) *resolver {
	return &resolver{
		id:      id,
		service: dnsmessage.MustNewName(serviceFQN),
		srv:     map[string]srvRecord{},
		txt:     map[string]map[string]string{},
		addrs:   map[string][]net.IP{},
	}
}

// key normalizes a DNS name for map lookups (names are case-insensitive).
func key(n dnsmessage.Name) string { return strings.ToLower(n.String()) }

// handle parses one packet and records everything relevant. Malformed packets
// and unrelated records are ignored. All sections are read because responders
// differ: Avahi puts everything in the answer section for legacy unicast,
// others use the additional section.
func (r *resolver) handle(pkt []byte) {
	var p dnsmessage.Parser
	h, err := p.Start(pkt)
	if err != nil || !h.Response {
		return
	}
	if err := p.SkipAllQuestions(); err != nil {
		return
	}
	sections := []struct {
		header func() (dnsmessage.ResourceHeader, error)
		skip   func() error
	}{
		{p.AnswerHeader, p.SkipAnswer},
		{p.AuthorityHeader, p.SkipAuthority},
		{p.AdditionalHeader, p.SkipAdditional},
	}
	for _, sec := range sections {
		for {
			rh, err := sec.header()
			if errors.Is(err, dnsmessage.ErrSectionDone) {
				break
			}
			if err != nil {
				return
			}
			if err := r.record(&p, rh, sec.skip); err != nil {
				return
			}
		}
	}
}

// record consumes the body of the current resource (skip discards it).
func (r *resolver) record(p *dnsmessage.Parser, rh dnsmessage.ResourceHeader, skip func() error) error {
	name := key(rh.Name)
	switch rh.Type {
	case dnsmessage.TypePTR:
		rr, err := p.PTRResource()
		if err != nil {
			return err
		}
		if name == key(r.service) && !slices.ContainsFunc(r.instances, func(n dnsmessage.Name) bool { return key(n) == key(rr.PTR) }) {
			r.instances = append(r.instances, rr.PTR)
		}
	case dnsmessage.TypeSRV:
		rr, err := p.SRVResource()
		if err != nil {
			return err
		}
		r.srv[name] = srvRecord{target: rr.Target, port: rr.Port}
	case dnsmessage.TypeTXT:
		rr, err := p.TXTResource()
		if err != nil {
			return err
		}
		kv := map[string]string{}
		for _, s := range rr.TXT {
			if k, v, ok := strings.Cut(s, "="); ok {
				kv[strings.ToLower(k)] = v
			}
		}
		r.txt[name] = kv
	case dnsmessage.TypeA:
		rr, err := p.AResource()
		if err != nil {
			return err
		}
		r.addAddr(name, net.IP(rr.A[:]))
	case dnsmessage.TypeAAAA:
		rr, err := p.AAAAResource()
		if err != nil {
			return err
		}
		r.addAddr(name, net.IP(rr.AAAA[:]))
	default:
		return skip()
	}
	return nil
}

func (r *resolver) addAddr(name string, ip net.IP) {
	for _, have := range r.addrs[name] {
		if have.Equal(ip) {
			return
		}
	}
	r.addrs[name] = append(r.addrs[name], slices.Clone(ip))
}

// hasAddressFor reports whether the SRV target of instance n has an address.
func (r *resolver) hasAddressFor(n dnsmessage.Name) bool {
	srv, ok := r.srv[key(n)]
	return ok && pickIP(r.addrs[key(srv.target)]) != nil
}

// resolve returns the URL of the first fully known instance, or the questions
// to ask next. A known address without TXT waits for TXT unless txtExpired.
func (r *resolver) resolve(txtExpired bool) (string, []dnsmessage.Question) {
	q := func(n dnsmessage.Name, t dnsmessage.Type) dnsmessage.Question {
		return dnsmessage.Question{Name: n, Type: t, Class: dnsmessage.ClassINET}
	}
	var next []dnsmessage.Question
	for _, inst := range r.instances {
		srv, ok := r.srv[key(inst)]
		if !ok {
			if next == nil {
				next = []dnsmessage.Question{q(inst, dnsmessage.TypeSRV), q(inst, dnsmessage.TypeTXT)}
			}
			continue
		}
		ip := pickIP(r.addrs[key(srv.target)])
		txt, haveTXT := r.txt[key(inst)]
		if ip == nil {
			if next == nil {
				next = []dnsmessage.Question{q(srv.target, dnsmessage.TypeA), q(srv.target, dnsmessage.TypeAAAA)}
				if !haveTXT {
					next = append(next, q(inst, dnsmessage.TypeTXT))
				}
			}
			continue
		}
		if haveTXT || txtExpired {
			return buildURL(ip, srv.port, txt), nil
		}
		if next == nil {
			next = []dnsmessage.Question{q(inst, dnsmessage.TypeTXT)}
		}
	}
	if next == nil {
		next = []dnsmessage.Question{q(r.service, dnsmessage.TypePTR)}
	}
	return "", next
}

// pickIP prefers IPv4, then a routable IPv6 address. Link-local IPv6 is
// skipped because it is unusable in a URL without an interface zone.
func pickIP(ips []net.IP) net.IP {
	var v6 net.IP
	for _, ip := range ips {
		if ip4 := ip.To4(); ip4 != nil {
			if !ip4.IsUnspecified() {
				return ip4
			}
			continue
		}
		if v6 == nil && !ip.IsLinkLocalUnicast() && !ip.IsUnspecified() {
			v6 = ip
		}
	}
	return v6
}

// buildURL renders scheme://ip:port[path] from the SRV/TXT data.
func buildURL(ip net.IP, port uint16, txt map[string]string) string {
	scheme := "http"
	if strings.EqualFold(txt["scheme"], "https") {
		scheme = "https"
	}
	u := url.URL{Scheme: scheme, Host: net.JoinHostPort(ip.String(), strconv.Itoa(int(port)))}
	if p := strings.Trim(strings.TrimSpace(txt["path"]), "/"); p != "" {
		u.Path = "/" + p
	}
	return u.String()
}
