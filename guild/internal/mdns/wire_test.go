package mdns

import (
	"bytes"
	"encoding/binary"
	"net/netip"
	"strings"
	"testing"
	"time"
)

// queryGolden returns the exact packet the package asks a .local
// name with: id 0, one ANY question, the unicast-response class.
func queryGolden() []byte {
	return []byte{
		0, 0, // id 0: the exchange has no retries to correlate
		0, 0, // flags: a plain query, no recursion wanted
		0, 1, // one question, all other sections empty
		0, 0, 0, 0, 0, 0,
		10, 'e', 'n', 'g', 'i', 'n', 'e', '-', 'b', 'o', 'x',
		5, 'l', 'o', 'c', 'a', 'l',
		0,      // root byte: the name is over
		0, 255, // type: ANY — A and AAAA in one message
		0x80, 1, // class IN, unicast response preferred
	}
}

// testLabels spells a hostname the DNS way, by hand — the packets
// the tests build are independent of nameWire and encodeQuery.
func testLabels(name string) []byte {
	var out []byte
	for _, label := range strings.Split(
		strings.TrimSuffix(strings.ToLower(name), "."), ".") {
		out = append(out, byte(len(label)))
		out = append(out, label...)
	}
	return append(out, 0)
}

// testRec is one resource record the tests build into a packet.
type testRec struct {
	name  string
	typ   uint16
	ttl   uint32
	rdata []byte
}

// answerPacket builds one response packet: a QR-marked header, the
// echoed question, then each group's records carried in its section
// — the first group in the answer section, the second in authority,
// the third in additional.
func answerPacket(groups ...[]testRec) []byte {
	for len(groups) < 3 {
		groups = append(groups, nil)
	}
	body := testLabels("query.example")
	body = append(body, 0x00, 0xff, 0x80, 0x01) // question type, class
	for _, group := range groups[:3] {
		for _, rec := range group {
			body = append(body, testLabels(rec.name)...)
			body = binary.BigEndian.AppendUint16(body, rec.typ)
			body = append(body, 0, 1) // class IN
			body = binary.BigEndian.AppendUint32(body, rec.ttl)
			body = binary.BigEndian.AppendUint16(body, uint16(len(rec.rdata)))
			body = append(body, rec.rdata...)
		}
	}
	header := []byte{
		0, 0, // id
		0x80, 0, // flags: response
		0, 1, // one question (the echoed one)
		byte(len(groups[0]) >> 8), byte(len(groups[0])),
		byte(len(groups[1]) >> 8), byte(len(groups[1])),
		byte(len(groups[2]) >> 8), byte(len(groups[2])),
	}
	return append(header, body...)
}

// aRec, aaaaRec, and txtRec name the records the tables reuse.
func aRec() testRec {
	return testRec{
		name:  "engine-box.local",
		typ:   typeA,
		ttl:   120,
		rdata: netip4("192.0.2.10"),
	}
}

func aaaaRec() testRec {
	return testRec{
		name:  "engine-box.local",
		typ:   typeAAAA,
		ttl:   300,
		rdata: netip6("2001:db8::10"),
	}
}

func txtRec() testRec {
	return testRec{
		name:  "engine-box.local",
		typ:   16,
		ttl:   4500,
		rdata: []byte{8, 'g', 'u', 'i', 'l', 'd', 'f', 'u', 'n'},
	}
}

// netip4 and netip6 spell an address as the bytes its rdata holds.
func netip4(s string) []byte {
	a := netip.MustParseAddr(s).As4()
	return a[:]
}

func netip6(s string) []byte {
	a := netip.MustParseAddr(s).As16()
	return a[:]
}

func TestEncodeQueryGolden(t *testing.T) {
	got, err := encodeQuery("engine-box.local")
	if err != nil {
		t.Fatalf("encodeQuery: %v", err)
	}
	if want := queryGolden(); !bytes.Equal(got, want) {
		t.Fatalf("encodeQuery gave %x, wanted %x", got, want)
	}
}

func TestEncodeQueryLowercasesTheName(t *testing.T) {
	got, err := encodeQuery("ENGINE-BOX.LOCAL")
	if err != nil {
		t.Fatalf("encodeQuery: %v", err)
	}
	if want := queryGolden(); !bytes.Equal(got, want) {
		t.Fatalf("encodeQuery gave %x, wanted %x", got, want)
	}
}

func TestEncodeQueryRefuses(t *testing.T) {
	cases := map[string]string{
		"empty name":  "",
		"empty label": "a..local",
		"long label":  strings.Repeat("x", 64) + ".local",
	}
	for name, host := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := encodeQuery(host)
			if err == nil {
				t.Fatalf("encodeQuery(%q) accepted the name", host)
			}
		})
	}
}

func TestDecodeNameReadsLabels(t *testing.T) {
	packet := append([]byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0},
		testLabels("engine-box.local")...)
	packet = append(packet, 't', 'r', 'a', 'i', 'l')
	name, next, err := decodeName(packet, 12)
	if err != nil {
		t.Fatalf("decodeName: %v", err)
	}
	if name != "engine-box.local" {
		t.Fatalf("decodeName read %q, wanted engine-box.local", name)
	}
	if next != len(packet)-len("trail") {
		t.Fatalf("decodeName ended at %d, wanted the root byte's tail", next)
	}
}

func TestDecodeNameFollowsThePointer(t *testing.T) {
	name := testLabels("engine-box.local")
	packet := make([]byte, 12, 12+len(name)+4+3)
	packet = append(packet, name...)
	packet = append(packet, 0, 1, 0x80, 1) // the question's type, class
	at := len(packet)
	packet = append(packet, 0xc0, 0x0c, 'i', 'n', 'g')
	got, next, err := decodeName(packet, at)
	if err != nil {
		t.Fatalf("decodeName: %v", err)
	}
	if got != "engine-box.local" {
		t.Fatalf("decodeName read %q, wanted engine-box.local", got)
	}
	if next != at+2 {
		t.Fatalf("decodeName ended at %d, wanted past the pointer", next)
	}
}

func TestDecodeNameRefuses(t *testing.T) {
	loop := append([]byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}, 0xc0, 0x0c)
	cases := map[string]struct {
		packet []byte
		off    int
	}{
		"self-pointing name": {loop, 12},
		"pointer at the end": {
			[]byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0xc0}, 12,
		},
		"off the packet's end": {
			[]byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 'e', 'n'}, 14,
		},
		"label past the packet": {
			append([]byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}, 9, 'e'), 12,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, _, err := decodeName(tc.packet, tc.off)
			if err == nil {
				t.Fatalf("decodeName accepted %v at %d", tc.packet, tc.off)
			}
		})
	}
}

func TestDecodeAnswersKeepsEverySection(t *testing.T) {
	// One record per section proves all three are read: answers,
	// authority, and additional are each a home for the records a
	// responder sent.
	packet := answerPacket(
		[]testRec{aRec()},
		[]testRec{aaaaRec()},
		[]testRec{txtRec()},
	)
	rs, err := decodeAnswers(packet)
	if err != nil {
		t.Fatalf("decodeAnswers: %v", err)
	}
	if len(rs) != 3 {
		t.Fatalf("decodeAnswers read %d records, wanted 3", len(rs))
	}
	if rs[0].typ != typeA || rs[1].typ != typeAAAA || rs[2].typ != 16 {
		t.Fatalf("decodeAnswers read %v, %v, %v — kept the section order",
			rs[0].typ, rs[1].typ, rs[2].typ)
	}
}

func TestDecodeAnswersRefuses(t *testing.T) {
	query := append(
		[]byte{0, 0, 0, 0, 0, 1, 0, 0, 0, 0, 0, 0},
		append(testLabels("engine-box.local"), 0, 255, 0x80, 1)...)
	short := answerPacket([]testRec{aRec()})
	cases := map[string]struct {
		packet []byte
	}{
		"shorter than a header": {
			[]byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0},
		},
		"no response bit": {query},
		"question name cut off": {
			append([]byte{0, 0, 0x80, 0, 0, 1, 0, 0, 0, 0, 0, 0}, 5, 'e'),
		},
		"question type cut off": {
			append([]byte{0, 0, 0x80, 0, 0, 1, 0, 0, 0, 0, 0, 0},
				1, 'e', 0),
		},
		"record header cut off": {
			append([]byte{0, 0, 0x80, 0, 0, 0, 0, 1, 0, 0, 0, 0},
				testLabels("engine-box.local")...),
		},
		"rdata cut off": {
			short[:len(short)-1],
		},
		"the record's name cuts off": {
			[]byte{0, 0, 0x80, 0, 0, 0, 0, 1, 0, 0, 0, 0, 5, 'e'},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := decodeAnswers(tc.packet)
			if err == nil {
				t.Fatalf("decodeAnswers accepted %q", name)
			}
		})
	}
}

func TestMatchAnswerTable(t *testing.T) {
	host := "engine-box.local"
	cases := map[string]struct {
		packet []byte
		addr   string
		ttl    time.Duration
		ok     bool
	}{
		"the A answer": {
			answerPacket([]testRec{aRec()}),
			"192.0.2.10", 2 * time.Minute, true,
		},
		"the AAAA answer alone": {
			answerPacket([]testRec{aaaaRec()}),
			"2001:db8::10", 5 * time.Minute, true,
		},
		"an A behind an AAAA": {
			answerPacket([]testRec{aaaaRec(), aRec()}),
			"192.0.2.10", 2 * time.Minute, true,
		},
		"an answer for another name": {
			answerPacket([]testRec{func() testRec {
				r := aRec()
				r.name = "elsewhere.local"
				return r
			}()}),
			"", 0, false,
		},
		"a record with no address in it": {
			answerPacket([]testRec{txtRec()}),
			"", 0, false,
		},
		"an A whose rdata is the wrong length": {
			answerPacket([]testRec{testRec{
				name:  host,
				typ:   typeA,
				ttl:   60,
				rdata: []byte{192, 0, 2},
			}}),
			"", 0, false,
		},
		"a packet that is still a query": {
			append([]byte{0, 0, 0, 0, 0, 1, 0, 0, 0, 0, 0, 0},
				append(testLabels(host), 0, 255, 0x80, 1)...),
			"", 0, false,
		},
		"an answer that cuts off mid-name": {
			append([]byte{0, 0, 0x80, 0, 0, 1, 0, 1, 0, 0, 0, 0}, 5, 'e'),
			"", 0, false,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			addr, ttl, ok := matchAnswer(tc.packet, host)
			if ok != tc.ok {
				t.Fatalf("matchAnswer(%q) = %v, wanted %v", name, ok, tc.ok)
			}
			if !ok {
				return
			}
			if addr != netip.MustParseAddr(tc.addr) {
				t.Fatalf("matchAnswer(%q) read %s, wanted %s",
					name, addr, tc.addr)
			}
			if ttl != tc.ttl {
				t.Fatalf("matchAnswer(%q) read a ttl of %s, wanted %s",
					name, ttl, tc.ttl)
			}
		})
	}
}
