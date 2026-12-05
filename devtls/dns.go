package devtls

import (
	"encoding/binary"
	"errors"
	"net"
	"strings"
	"sync"
)

// DNS wire constants (RFC 1035, RFC 3596).
const (
	dnsTypeA    = 1
	dnsTypeAAAA = 28
	dnsTypeANY  = 255
	dnsClassIN  = 1

	rcodeOK       = 0
	rcodeFormErr  = 1
	rcodeNotImp   = 4
	rcodeRefused  = 5
	dnsHeaderSize = 12
)

// DNSServer answers A and AAAA queries for every name under TLD with the
// loopback addresses, and refuses names outside it. It is a UDP server.
type DNSServer struct {
	// Addr is the UDP address to listen on, such as 127.0.0.1:53535.
	Addr string
	// TLD is the zone it answers for; empty means "test".
	TLD string
	// TTL of the answers in seconds; zero means 5.
	TTL uint32

	mu   sync.Mutex
	conn net.PacketConn
}

// Start listens and answers in the background. It returns the address it
// listens on, so Addr may use port 0.
func (s *DNSServer) Start() (net.Addr, error) {
	conn, err := net.ListenPacket("udp", s.Addr)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.conn = conn
	s.mu.Unlock()
	go s.serve(conn)
	return conn.LocalAddr(), nil
}

func (s *DNSServer) serve(conn net.PacketConn) {
	buf := make([]byte, 1500)
	tld, ttl := s.TLD, s.TTL
	if tld == "" {
		tld = "test"
	}
	if ttl == 0 {
		ttl = 5
	}
	for {
		n, addr, err := conn.ReadFrom(buf)
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		if resp := Answer(buf[:n], tld, ttl); resp != nil {
			_, _ = conn.WriteTo(resp, addr)
		}
	}
}

// Close stops the server.
func (s *DNSServer) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conn == nil {
		return nil
	}
	err := s.conn.Close()
	s.conn = nil
	return err
}

// Answer builds the response to one DNS query message, or returns nil for
// a message too short to answer. Names under tld get 127.0.0.1 for A and
// ::1 for AAAA (both for ANY) and an empty answer for other types; other
// names get REFUSED, since the OS sends only tld here.
func Answer(query []byte, tld string, ttl uint32) []byte {
	if len(query) < dnsHeaderSize {
		return nil
	}
	id := binary.BigEndian.Uint16(query[0:2])
	flags := binary.BigEndian.Uint16(query[2:4])
	if flags&0x8000 != 0 {
		return nil // a response, not a query
	}
	opcode := (flags >> 11) & 0xF
	rd := flags & 0x0100
	header := func(rcode uint16, qd, an uint16) []byte {
		h := make([]byte, dnsHeaderSize)
		binary.BigEndian.PutUint16(h[0:2], id)
		binary.BigEndian.PutUint16(h[2:4], 0x8000|opcode<<11|0x0400|rd|rcode)
		binary.BigEndian.PutUint16(h[4:6], qd)
		binary.BigEndian.PutUint16(h[6:8], an)
		return h
	}
	if opcode != 0 {
		return header(rcodeNotImp, 0, 0)
	}
	if binary.BigEndian.Uint16(query[4:6]) != 1 {
		return header(rcodeFormErr, 0, 0)
	}
	name, end, ok := readName(query, dnsHeaderSize)
	if !ok || end+4 > len(query) {
		return header(rcodeFormErr, 0, 0)
	}
	qtype := binary.BigEndian.Uint16(query[end : end+2])
	qclass := binary.BigEndian.Uint16(query[end+2 : end+4])
	question := query[dnsHeaderSize : end+4]

	tld = strings.ToLower(strings.Trim(tld, "."))
	lname := strings.ToLower(name)
	if lname != tld && !strings.HasSuffix(lname, "."+tld) {
		return append(header(rcodeRefused, 1, 0), question...)
	}
	var answers [][]byte
	if qclass == dnsClassIN {
		if qtype == dnsTypeA || qtype == dnsTypeANY {
			answers = append(answers, rr(dnsTypeA, ttl, net.IPv4(127, 0, 0, 1).To4()))
		}
		if qtype == dnsTypeAAAA || qtype == dnsTypeANY {
			answers = append(answers, rr(dnsTypeAAAA, ttl, net.IPv6loopback))
		}
	}
	out := append(header(rcodeOK, 1, uint16(len(answers))), question...)
	for _, a := range answers {
		out = append(out, a...)
	}
	return out
}

// rr is one answer record whose name points at the question (offset 12).
func rr(typ uint16, ttl uint32, data []byte) []byte {
	b := make([]byte, 12, 12+len(data))
	binary.BigEndian.PutUint16(b[0:2], 0xC000|dnsHeaderSize)
	binary.BigEndian.PutUint16(b[2:4], typ)
	binary.BigEndian.PutUint16(b[4:6], dnsClassIN)
	binary.BigEndian.PutUint32(b[6:10], ttl)
	binary.BigEndian.PutUint16(b[10:12], uint16(len(data)))
	return append(b, data...)
}

// readName reads an uncompressed name at off and returns it in dotted form
// and the offset after it. A question name is never compressed, so a
// pointer is a format error.
func readName(msg []byte, off int) (string, int, bool) {
	var labels []string
	total := 0
	for {
		if off >= len(msg) {
			return "", 0, false
		}
		n := int(msg[off])
		off++
		if n == 0 {
			break
		}
		if n&0xC0 != 0 || off+n > len(msg) {
			return "", 0, false
		}
		total += n + 1
		if total > 255 {
			return "", 0, false
		}
		labels = append(labels, string(msg[off:off+n]))
		off += n
	}
	return strings.Join(labels, "."), off, true
}
