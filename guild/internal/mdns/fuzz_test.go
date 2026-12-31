package mdns

import (
	"testing"
)

// FuzzDecodeAnswers throws the LAN's packets at the decoder. Every
// datagram the exchange socket reads may be a responder's answer, a
// neighboring querier's query, a fragment, or nothing at all: the
// invariant is the reader's whole contract — readable records, or an
// error that matchAnswer has already folded into "keep waiting",
// never a panic.
func FuzzDecodeAnswers(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte("\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00"))
	f.Add([]byte("\x00\x00\x00\x00\x00\x01\x00\x00\x00\x00\x00\x00"))
	f.Add(queryGolden())
	f.Add([]byte(string(queryGolden()[:12]) + "\xc0\x0c"))
	f.Add([]byte(string(queryGolden()[:12]) + "\x09en"))
	f.Add(answerPacket([]testRec{aRec()}))
	f.Add(answerPacket([]testRec{aRec(), aaaaRec(), txtRec()}))
	f.Add(answerPacket([]testRec{aRec()}, nil, []testRec{txtRec()}))
	f.Add(answerPacket(nil, nil, []testRec{aRec()}))
	f.Add(answerPacket([]testRec{
		{name: "engine-box.local", typ: typeA, ttl: 60, rdata: []byte{192}},
	}))
	f.Add(answerPacket([]testRec{
		{name: "engine-box.local", typ: typeAAAA, ttl: 60,
			rdata: make([]byte, 15)},
	}))
	f.Add(queryGolden()[:11])
	f.Fuzz(func(t *testing.T, packet []byte) {
		rs, err := decodeAnswers(packet)
		if err != nil {
			return
		}
		for _, rec := range rs {
			if rec.addr.IsValid() && rec.typ != typeA && rec.typ != typeAAAA {
				t.Fatalf(
					"decodeAnswers(%x) put an address in a %d record",
					packet, rec.typ)
			}
		}
	})
}
