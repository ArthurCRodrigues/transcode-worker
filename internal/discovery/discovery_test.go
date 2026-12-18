package discovery

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// responder is a fake mDNS responder speaking legacy unicast on 127.0.0.1.
type responder struct {
	t    *testing.T
	conn *net.UDPConn

	instance, host string
	ip4, ip6       net.IP
	port           uint16
	txt            []string // nil: the service has no TXT record

	// What the PTR answer carries along.
	withSRV, withTXT, withA bool
	allInAnswers            bool // Avahi style: aux records in the answer section
	answerA                 bool // answer direct A/AAAA queries
	dropFirst               int  // ignore this many queries (lossy Wi-Fi)
	sendGarbageFirst        bool

	mu      sync.Mutex
	queries [][]dnsmessage.Question
}

func newResponder(t *testing.T) *responder {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	r := &responder{
		t: t, conn: conn,
		instance: "Transcode orchestrator on nas." + serviceFQN,
		host:     "nas.local.",
		ip4:      net.IPv4(192, 168, 1, 10),
		port:     8080,
		withSRV:  true, withTXT: true, withA: true, answerA: true,
		txt: []string{"path=/"},
	}
	t.Cleanup(func() { conn.Close() })
	return r
}

func (r *responder) start() *net.UDPAddr {
	go r.serve()
	return r.conn.LocalAddr().(*net.UDPAddr)
}

func (r *responder) asked() [][]dnsmessage.Question {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([][]dnsmessage.Question(nil), r.queries...)
}

func (r *responder) serve() {
	buf := make([]byte, 9000)
	for {
		n, from, err := r.conn.ReadFromUDP(buf)
		if err != nil {
			return
		}
		var p dnsmessage.Parser
		h, err := p.Start(buf[:n])
		if err != nil || h.Response {
			continue
		}
		qs, err := p.AllQuestions()
		if err != nil {
			continue
		}
		r.mu.Lock()
		r.queries = append(r.queries, qs)
		drop := len(r.queries) <= r.dropFirst
		r.mu.Unlock()
		if drop {
			continue
		}
		if r.sendGarbageFirst {
			r.sendGarbageFirst = false
			r.conn.WriteToUDP([]byte{0xde, 0xad, 0xbe, 0xef}, from)
			q, _ := buildQuery(h.ID, qs) // a query, not a response: must be ignored
			r.conn.WriteToUDP(q, from)
		}
		if msg := r.reply(h.ID, qs); msg != nil {
			r.conn.WriteToUDP(msg, from)
		}
	}
}

func (r *responder) reply(id uint16, qs []dnsmessage.Question) []byte {
	name := func(s string) dnsmessage.Name { return dnsmessage.MustNewName(s) }
	hdr := func(n string, t dnsmessage.Type) dnsmessage.ResourceHeader {
		// Real responders set the cache-flush bit on unique records.
		return dnsmessage.ResourceHeader{Name: name(n), Type: t, Class: dnsmessage.ClassINET | 0x8000, TTL: 10}
	}
	type rec func(*dnsmessage.Builder) error
	srv := func(b *dnsmessage.Builder) error {
		return b.SRVResource(hdr(r.instance, dnsmessage.TypeSRV), dnsmessage.SRVResource{Target: name(r.host), Port: r.port})
	}
	txt := func(b *dnsmessage.Builder) error {
		return b.TXTResource(hdr(r.instance, dnsmessage.TypeTXT), dnsmessage.TXTResource{TXT: r.txt})
	}
	a := func(b *dnsmessage.Builder) error {
		var v [4]byte
		copy(v[:], r.ip4.To4())
		return b.AResource(hdr(r.host, dnsmessage.TypeA), dnsmessage.AResource{A: v})
	}
	aaaa := func(b *dnsmessage.Builder) error {
		var v [16]byte
		copy(v[:], r.ip6.To16())
		return b.AAAAResource(hdr(r.host, dnsmessage.TypeAAAA), dnsmessage.AAAAResource{AAAA: v})
	}

	var answers, extra []rec
	for _, q := range qs {
		qn := strings.ToLower(q.Name.String())
		switch {
		case q.Type == dnsmessage.TypePTR && qn == strings.ToLower(serviceFQN):
			answers = append(answers, func(b *dnsmessage.Builder) error {
				return b.PTRResource(dnsmessage.ResourceHeader{Name: name(serviceFQN), Type: dnsmessage.TypePTR, Class: dnsmessage.ClassINET, TTL: 10},
					dnsmessage.PTRResource{PTR: name(r.instance)})
			})
			if r.withSRV {
				extra = append(extra, srv)
			}
			if r.withTXT && r.txt != nil {
				extra = append(extra, txt)
			}
			if r.withA && r.ip4 != nil {
				extra = append(extra, a)
			}
		case q.Type == dnsmessage.TypeSRV && qn == strings.ToLower(r.instance):
			answers = append(answers, srv)
		case q.Type == dnsmessage.TypeTXT && qn == strings.ToLower(r.instance) && r.txt != nil:
			answers = append(answers, txt)
		case q.Type == dnsmessage.TypeA && qn == r.host && r.answerA && r.ip4 != nil:
			answers = append(answers, a)
		case q.Type == dnsmessage.TypeAAAA && qn == r.host && r.answerA && r.ip6 != nil:
			answers = append(answers, aaaa)
		}
	}
	if r.ip4 == nil && r.ip6 != nil && r.withA {
		extra = append(extra, aaaa)
	}
	if len(answers) == 0 {
		return nil // mDNS responders stay silent when they have nothing
	}
	if r.allInAnswers {
		answers, extra = append(answers, extra...), nil
	}
	b := dnsmessage.NewBuilder(nil, dnsmessage.Header{ID: id, Response: true, Authoritative: true})
	b.EnableCompression()
	must := func(err error) {
		if err != nil {
			r.t.Error(err)
		}
	}
	must(b.StartQuestions())
	for _, q := range qs { // legacy unicast replies repeat the question
		must(b.Question(q))
	}
	must(b.StartAnswers())
	for _, f := range answers {
		must(f(&b))
	}
	must(b.StartAdditionals())
	for _, f := range extra {
		must(f(&b))
	}
	msg, err := b.Finish()
	must(err)
	return msg
}

func hasQuestion(qss [][]dnsmessage.Question, t dnsmessage.Type) bool {
	for _, qs := range qss {
		for _, q := range qs {
			if q.Type == t {
				return true
			}
		}
	}
	return false
}

func TestLookupFullAnswer(t *testing.T) {
	r := newResponder(t)
	r.txt = []string{"path=/orch/", "scheme=HTTPS", "version=1", "flag"}
	r.port = 8443
	got, err := lookup(context.Background(), 2*time.Second, r.start(), false)
	if err != nil || got != "https://192.168.1.10:8443/orch" {
		t.Fatalf("got %q %v", got, err)
	}
	if qs := r.asked(); len(qs) != 1 || qs[0][0].Type != dnsmessage.TypePTR {
		t.Fatalf("expected a single PTR query, got %v", qs)
	}
}

func TestLookupAvahiStyleAllInAnswers(t *testing.T) {
	r := newResponder(t)
	r.allInAnswers = true
	got, err := lookup(context.Background(), 2*time.Second, r.start(), false)
	if err != nil || got != "http://192.168.1.10:8080" {
		t.Fatalf("got %q %v", got, err)
	}
}

func TestLookupFollowsUpMissingA(t *testing.T) {
	r := newResponder(t)
	r.withA = false
	got, err := lookup(context.Background(), 2*time.Second, r.start(), false)
	if err != nil || got != "http://192.168.1.10:8080" {
		t.Fatalf("got %q %v", got, err)
	}
	if !hasQuestion(r.asked(), dnsmessage.TypeA) {
		t.Fatalf("no follow-up A query: %v", r.asked())
	}
}

func TestLookupFollowsUpMissingSRV(t *testing.T) {
	r := newResponder(t)
	r.withSRV, r.withTXT, r.withA = false, false, false
	r.txt = []string{"path=api"}
	got, err := lookup(context.Background(), 2*time.Second, r.start(), false)
	if err != nil || got != "http://192.168.1.10:8080/api" {
		t.Fatalf("got %q %v", got, err)
	}
	qs := r.asked()
	if !hasQuestion(qs, dnsmessage.TypeSRV) || !hasQuestion(qs, dnsmessage.TypeA) {
		t.Fatalf("missing follow-ups: %v", qs)
	}
}

func TestLookupWithoutTXT(t *testing.T) {
	r := newResponder(t)
	r.txt = nil
	start := time.Now()
	got, err := lookup(context.Background(), 2*time.Second, r.start(), false)
	if err != nil || got != "http://192.168.1.10:8080" {
		t.Fatalf("got %q %v", got, err)
	}
	if el := time.Since(start); el > time.Second {
		t.Fatalf("waited %v for an optional TXT record", el)
	}
}

func TestLookupIPv6Only(t *testing.T) {
	r := newResponder(t)
	r.ip4 = nil
	r.ip6 = net.ParseIP("2001:db8::10")
	got, err := lookup(context.Background(), 2*time.Second, r.start(), false)
	if err != nil || got != "http://[2001:db8::10]:8080" {
		t.Fatalf("got %q %v", got, err)
	}
}

func TestLookupSurvivesLossAndGarbage(t *testing.T) {
	r := newResponder(t)
	r.dropFirst = 2
	r.sendGarbageFirst = true
	got, err := lookup(context.Background(), 3*time.Second, r.start(), false)
	if err != nil || got != "http://192.168.1.10:8080" {
		t.Fatalf("got %q %v", got, err)
	}
	if n := len(r.asked()); n < 3 {
		t.Fatalf("expected resends, saw %d queries", n)
	}
}

func silentPeer(t *testing.T) *net.UDPAddr {
	r := newResponder(t)
	r.dropFirst = 1 << 30
	return r.start()
}

func TestLookupTimeout(t *testing.T) {
	start := time.Now()
	_, err := lookup(context.Background(), 400*time.Millisecond, silentPeer(t), false)
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("got %v", err)
	}
	if el := time.Since(start); el < 400*time.Millisecond || el > 2*time.Second {
		t.Fatalf("returned after %v", el)
	}
}

func TestLookupContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	start := time.Now()
	_, err := lookup(ctx, 10*time.Second, silentPeer(t), false)
	if !errors.Is(err, context.Canceled) || time.Since(start) > 2*time.Second {
		t.Fatalf("cancel: %v after %v", err, time.Since(start))
	}

	ctx, cancel = context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_, err = lookup(ctx, 10*time.Second, silentPeer(t), false)
	if !errors.Is(err, ErrNotFound) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("deadline: %v", err)
	}
}

// Smoke test of the real multicast path: it must return within the timeout
// whether or not an orchestrator exists on this network.
func TestLookupMulticastSmoke(t *testing.T) {
	if testing.Short() {
		t.Skip("touches the network")
	}
	start := time.Now()
	u, err := Lookup(context.Background(), 300*time.Millisecond)
	if err != nil && !errors.Is(err, ErrNotFound) {
		t.Fatalf("unexpected error: %v", err)
	}
	if el := time.Since(start); el > 2*time.Second {
		t.Fatalf("took %v", el)
	}
	t.Logf("result: %q %v", u, err)
}

func TestBuildQuery(t *testing.T) {
	r := newResolver(4242)
	_, qs := r.resolve(false)
	msg, err := buildQuery(r.id, qs)
	if err != nil {
		t.Fatal(err)
	}
	var p dnsmessage.Parser
	h, err := p.Start(msg)
	if err != nil || h.ID != 4242 || h.Response || h.RecursionDesired {
		t.Fatalf("header %+v %v", h, err)
	}
	got, err := p.AllQuestions()
	if err != nil || len(got) != 1 || got[0].Type != dnsmessage.TypePTR ||
		got[0].Class != dnsmessage.ClassINET || got[0].Name.String() != "_transcode-orch._tcp.local." {
		t.Fatalf("questions %+v %v", got, err)
	}
}

func TestResolverIgnoresUnrelatedRecords(t *testing.T) {
	r := newResolver(1)
	b := dnsmessage.NewBuilder(nil, dnsmessage.Header{Response: true})
	b.StartAnswers()
	b.PTRResource(dnsmessage.ResourceHeader{Name: dnsmessage.MustNewName("_http._tcp.local."), Type: dnsmessage.TypePTR, Class: dnsmessage.ClassINET},
		dnsmessage.PTRResource{PTR: dnsmessage.MustNewName("printer._http._tcp.local.")})
	b.CNAMEResource(dnsmessage.ResourceHeader{Name: dnsmessage.MustNewName("x.local."), Type: dnsmessage.TypeCNAME, Class: dnsmessage.ClassINET},
		dnsmessage.CNAMEResource{CNAME: dnsmessage.MustNewName("y.local.")})
	msg, _ := b.Finish()
	r.handle(msg)
	if len(r.instances) != 0 {
		t.Fatalf("picked up an unrelated service: %v", r.instances)
	}
	r.handle(nil)
	r.handle([]byte{1, 2, 3})
}

func TestPickIPAndBuildURL(t *testing.T) {
	ll := net.ParseIP("fe80::1")
	v6 := net.ParseIP("fd00::5")
	v4 := net.IPv4(10, 0, 0, 2)
	if got := pickIP([]net.IP{ll, v6, v4}); !got.Equal(v4) {
		t.Errorf("IPv4 must win: %v", got)
	}
	if got := pickIP([]net.IP{ll, v6}); !got.Equal(v6) {
		t.Errorf("routable IPv6 next: %v", got)
	}
	if got := pickIP([]net.IP{ll}); got != nil {
		t.Errorf("link-local alone is unusable: %v", got)
	}
	for _, tc := range []struct {
		txt  map[string]string
		want string
	}{
		{nil, "http://10.0.0.2:80"},
		{map[string]string{"path": ""}, "http://10.0.0.2:80"},
		{map[string]string{"path": "/"}, "http://10.0.0.2:80"},
		{map[string]string{"path": "/a/b/"}, "http://10.0.0.2:80/a/b"},
		{map[string]string{"path": "with space"}, "http://10.0.0.2:80/with%20space"},
		{map[string]string{"scheme": "https"}, "https://10.0.0.2:80"},
		{map[string]string{"scheme": "gopher"}, "http://10.0.0.2:80"},
	} {
		if got := buildURL(v4, 80, tc.txt); got != tc.want {
			t.Errorf("%v: got %q want %q", tc.txt, got, tc.want)
		}
	}
}
