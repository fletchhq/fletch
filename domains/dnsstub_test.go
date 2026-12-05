package domains

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"strings"
	"testing"

	"golang.org/x/net/dns/dnsmessage"
)

// rec is what the stub answers for one name.
type rec struct {
	cname    string
	a, aaaa  []string
	txt      []string
	servfail bool
}

// startDNS serves zone over UDP on loopback and returns a pure-Go resolver
// that asks only it.
func startDNS(t *testing.T, zone map[string]rec) *net.Resolver {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pc.Close() })
	go func() {
		buf := make([]byte, 1500)
		for {
			n, addr, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			if out, err := answer(buf[:n], zone); err == nil {
				_, _ = pc.WriteTo(out, addr)
			}
		}
	}()
	server := pc.LocalAddr().String()
	return &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "udp", server)
	}}
}

func answer(query []byte, zone map[string]rec) ([]byte, error) {
	var p dnsmessage.Parser
	h, err := p.Start(query)
	if err != nil {
		return nil, err
	}
	q, err := p.Question()
	if err != nil {
		return nil, err
	}
	name := strings.TrimSuffix(strings.ToLower(q.Name.String()), ".")
	rh := dnsmessage.Header{ID: h.ID, Response: true, Authoritative: true, RecursionDesired: h.RecursionDesired, RecursionAvailable: true}
	type rr struct {
		name string
		body dnsmessage.ResourceBody
	}
	var rrs []rr
	cur := name
	for range 8 {
		r, ok := zone[cur]
		if !ok {
			if cur == name {
				rh.RCode = dnsmessage.RCodeNameError
			}
			break
		}
		if r.servfail {
			rh.RCode = dnsmessage.RCodeServerFailure
			break
		}
		if r.cname != "" && q.Type != dnsmessage.TypeCNAME {
			rrs = append(rrs, rr{cur, &dnsmessage.CNAMEResource{CNAME: dnsmessage.MustNewName(r.cname + ".")}})
			cur = r.cname
			continue
		}
		switch q.Type {
		case dnsmessage.TypeA:
			for _, a := range r.a {
				rrs = append(rrs, rr{cur, &dnsmessage.AResource{A: netip.MustParseAddr(a).As4()}})
			}
		case dnsmessage.TypeAAAA:
			for _, a := range r.aaaa {
				rrs = append(rrs, rr{cur, &dnsmessage.AAAAResource{AAAA: netip.MustParseAddr(a).As16()}})
			}
		case dnsmessage.TypeTXT:
			for _, s := range r.txt {
				rrs = append(rrs, rr{cur, &dnsmessage.TXTResource{TXT: []string{s}}})
			}
		case dnsmessage.TypeCNAME:
			if r.cname != "" {
				rrs = append(rrs, rr{cur, &dnsmessage.CNAMEResource{CNAME: dnsmessage.MustNewName(r.cname + ".")}})
			}
		}
		break
	}
	b := dnsmessage.NewBuilder(nil, rh)
	b.EnableCompression()
	if err := b.StartQuestions(); err != nil {
		return nil, err
	}
	if err := b.Question(q); err != nil {
		return nil, err
	}
	if err := b.StartAnswers(); err != nil {
		return nil, err
	}
	for _, r := range rrs {
		hdr := dnsmessage.ResourceHeader{Name: dnsmessage.MustNewName(r.name + "."), Class: dnsmessage.ClassINET, TTL: 60}
		switch body := r.body.(type) {
		case *dnsmessage.AResource:
			err = b.AResource(hdr, *body)
		case *dnsmessage.AAAAResource:
			err = b.AAAAResource(hdr, *body)
		case *dnsmessage.TXTResource:
			err = b.TXTResource(hdr, *body)
		case *dnsmessage.CNAMEResource:
			err = b.CNAMEResource(hdr, *body)
		default:
			err = errors.New("unsupported record")
		}
		if err != nil {
			return nil, err
		}
	}
	return b.Finish()
}
