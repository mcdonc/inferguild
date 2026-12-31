package mdns

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"time"
)

// One query, one question, one name. The question's type is ANY so
// the responder sends its A and AAAA records in one message; the
// class is IN with the high bit set, the unicast-response preference
// (RFC 6762 §5.1, §6.7): a responder that hears the query answers
// this socket directly instead of flooding the LAN.
const (
	typeAny = 255
	classQU = 0x8001
)

// qrBit and typeA/typeAAAA are the wire facts matchAnswer filters
// on: a packet that does not carry the response bit is a query (this
// socket's own echo and other queriers' queries among them) and is
// never an answer.
const (
	qrBit    = 0x8000
	typeA    = 1
	typeAAAA = 28
)

// record is one resource record from a response: the name it answers
// for, its TTL, and — for the A and AAAA records at most — the
// address inside. Any other type decodes with the address unset.
type record struct {
	name string
	typ  uint16
	ttl  time.Duration
	addr netip.Addr
}

// errNotAResponse marks a packet whose header says question, not
// answer: this socket's own query echo and the other queriers'
// queries are datagrams the LAN carries and matchAnswer reads as no
// answer, keeping the window open.
var errNotAResponse = errors.New(
	"mdns: the packet is a query, not an answer")

// encodeQuery writes the packet a resolve asks with: the header, the
// name, and the single ANY question. The id holds zero for the same
// reason the question count holds one — the multicast exchange has
// no retry logic to correlate answers against (RFC 6762 §18.1), and
// the name filter does all the matching.
func encodeQuery(host string) ([]byte, error) {
	name, err := nameWire(strings.ToLower(host))
	if err != nil {
		return nil, err
	}
	msg := make([]byte, 12, 12+len(name)+4)
	binary.BigEndian.PutUint16(msg[4:6], 1)
	msg = append(msg, name...)
	msg = binary.BigEndian.AppendUint16(msg, typeAny)
	return binary.BigEndian.AppendUint16(msg, classQU), nil
}

// nameWire spells a hostname the DNS way: each label behind a length
// byte, the root byte at the end. A label the DNS length allows
// nothing for — empty, or past 63 bytes — refuses the query before
// it is ever written.
func nameWire(name string) ([]byte, error) {
	name = strings.TrimSuffix(name, ".")
	out := make([]byte, 0, len(name)+2)
	for _, label := range strings.Split(name, ".") {
		if label == "" || len(label) > 63 {
			return nil, fmt.Errorf(
				"mdns: %q is not a DNS label of %q", label, name)
		}
		out = append(out, byte(len(label)))
		out = append(out, label...)
	}
	return append(out, 0), nil
}

// decodeAnswers reads a response packet into its resource records:
// header, the question sections skipped name by name, then every
// record the answer, authority, and additional sections carry —
// mDNS answers park new records in any of the three.
func decodeAnswers(packet []byte) ([]record, error) {
	if len(packet) < 12 {
		return nil, errShortPacket
	}
	if binary.BigEndian.Uint16(packet[2:4])&qrBit == 0 {
		return nil, errNotAResponse
	}
	off, err := skipQuestions(packet)
	if err != nil {
		return nil, err
	}
	var out []record
	sections := [3]int{
		int(binary.BigEndian.Uint16(packet[6:8])),
		int(binary.BigEndian.Uint16(packet[8:10])),
		int(binary.BigEndian.Uint16(packet[10:12])),
	}
	for _, n := range sections {
		out, off, err = decodeRecords(packet, off, n, out)
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// skipQuestions walks the question sections' names: one name and a
// type/class pair per question, counted in the header.
func skipQuestions(packet []byte) (int, error) {
	off := 12
	for q := binary.BigEndian.Uint16(packet[4:6]); q > 0; q-- {
		_, next, err := decodeName(packet, off)
		if err != nil {
			return 0, err
		}
		if next+4 > len(packet) {
			return 0, errShortPacket
		}
		off = next + 4
	}
	return off, nil
}

// decodeRecords reads n records from off: name, type, class, TTL,
// rdata — the address copied out of A and AAAA records only, and
// well-formed answers of every other kind carried without one.
func decodeRecords(
	packet []byte, off, n int, out []record,
) ([]record, int, error) {
	for ; n > 0; n-- {
		name, next, err := decodeName(packet, off)
		if err != nil {
			return nil, 0, err
		}
		if next+10 > len(packet) {
			return nil, 0, errShortPacket
		}
		typ := binary.BigEndian.Uint16(packet[next : next+2])
		ttl := time.Duration(binary.BigEndian.Uint32(
			packet[next+4:next+8])) * time.Second
		rd := int(binary.BigEndian.Uint16(packet[next+8 : next+10]))
		start := next + 10
		if start+rd > len(packet) {
			return nil, 0, errShortPacket
		}
		rec := record{
			name: strings.ToLower(name),
			typ:  typ,
			ttl:  ttl,
		}
		switch typ {
		case typeA:
			if rd == 4 {
				var a [4]byte
				copy(a[:], packet[start:start+4])
				rec.addr = netip.AddrFrom4(a)
			}
		case typeAAAA:
			if rd == 16 {
				var a [16]byte
				copy(a[:], packet[start:start+16])
				rec.addr = netip.AddrFrom16(a).Unmap()
			}
		}
		out = append(out, rec)
		off = start + rd
	}
	return out, off, nil
}

// decodeName reads the name at off: its labels, compression pointers
// followed where they stand, the offset of the byte after the name
// wherever it ended. Looped pointers and names that run off the
// packet refuse the read — matchAnswer already treats every refusal
// as no answer.
func decodeName(packet []byte, off int) (string, int, error) {
	var parts []string
	hops, end := 0, -1
	for {
		if off < 0 || off >= len(packet) {
			return "", 0, errShortPacket
		}
		switch c := int(packet[off]); {
		case c == 0:
			if end < 0 {
				end = off + 1
			}
			return strings.Join(parts, "."), end, nil
		case c >= 0xc0:
			if off+1 >= len(packet) {
				return "", 0, errShortPacket
			}
			if end < 0 {
				end = off + 2
			}
			hops++
			if hops > 8 {
				return "", 0, errShortPacket
			}
			off = (c&0x3f)<<8 | int(packet[off+1])
		default:
			if off+1+c > len(packet) {
				return "", 0, errShortPacket
			}
			parts = append(parts, string(packet[off+1:off+1+c]))
			off += 1 + c
		}
	}
}
