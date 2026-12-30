package transport

import (
	"bytes"
	"encoding/binary"
	"sync"
	"sync/atomic"
	"testing"
)

func testKey(b byte) []byte {
	k := make([]byte, 32)
	for i := range k {
		k[i] = b + byte(i)
	}
	return k
}

func TestPacketRoundtripChannels(t *testing.T) {
	sid := testSessionID(t)
	payloads := [][]byte{
		{},
		{0x01},
		bytes.Repeat([]byte("a"), 1154),
	}
	for ch := ChannelVideo; ch <= ChannelFeedback; ch++ {
		key := testKey(ch * 17)
		for _, payload := range payloads {
			p := Packet{
				Channel:   ch,
				Flags:     0x07,
				SessionID: sid,
				Seq:       42,
				Payload:   payload,
			}
			wire, err := EncodePacket(p, key)
			if err != nil {
				t.Fatalf("channel %d payload %d: EncodePacket: %v", ch, len(payload), err)
			}
			if len(wire) != HeaderSize+len(payload)+16 {
				t.Fatalf("channel %d: wire len = %d, want %d", ch, len(wire), HeaderSize+len(payload)+16)
			}
			if len(wire) > MaxDatagramBytes {
				t.Fatalf("channel %d: wire len %d exceeds max", ch, len(wire))
			}
			// Non-empty plaintext must not appear in ciphertext.
			if len(payload) >= 4 && bytes.Contains(wire[HeaderSize:], payload[:4]) {
				t.Fatalf("channel %d: ciphertext leaks plaintext", ch)
			}
			got, err := DecodePacket(wire, key)
			if err != nil {
				t.Fatalf("channel %d payload %d: DecodePacket: %v", ch, len(payload), err)
			}
			if got.Channel != ch || got.Flags != p.Flags || got.SessionID != sid || got.Seq != 42 {
				t.Fatalf("channel %d: decoded header mismatch: %+v", ch, got)
			}
			if !bytes.Equal(got.Payload, payload) {
				t.Fatalf("channel %d payload %d: decoded payload mismatch", ch, len(payload))
			}
		}
	}
}

func TestEncodePacketHeaderLayout(t *testing.T) {
	sid := testSessionID(t)
	key := testKey(1)
	payload := []byte("hello")
	wire, err := EncodePacket(Packet{
		Channel:   ChannelAudio,
		Flags:     0x5,
		SessionID: sid,
		Seq:       0x0102030405060708,
		Payload:   payload,
	}, key)
	if err != nil {
		t.Fatalf("EncodePacket: %v", err)
	}
	if wire[0] != Magic || wire[1] != Version || wire[2] != ChannelAudio || wire[3] != 0x5 {
		t.Fatalf("header bytes = %x", wire[:4])
	}
	if !bytes.Equal(wire[4:20], sid[:]) {
		t.Fatalf("session id bytes = %x, want %x", wire[4:20], sid[:])
	}
	if seq := binary.BigEndian.Uint64(wire[20:28]); seq != 0x0102030405060708 {
		t.Fatalf("seq = %x", seq)
	}
	if plen := binary.BigEndian.Uint16(wire[28:30]); int(plen) != len(payload)+16 {
		t.Fatalf("payload_len = %d, want %d", plen, len(payload)+16)
	}
}

func TestEncodePacketValidation(t *testing.T) {
	sid := testSessionID(t)
	key := testKey(3)
	valid := func() Packet {
		return Packet{Channel: ChannelVideo, SessionID: sid, Seq: 1, Payload: []byte("x")}
	}

	// Invalid channel.
	for _, ch := range []byte{5, 100, 255} {
		p := valid()
		p.Channel = ch
		if _, err := EncodePacket(p, key); err == nil {
			t.Fatalf("EncodePacket accepted channel %d", ch)
		}
	}
	// Bad key lengths.
	for _, n := range []int{0, 16, 31, 33} {
		p := valid()
		if _, err := EncodePacket(p, make([]byte, n)); err == nil {
			t.Fatalf("EncodePacket accepted key len %d", n)
		}
	}
	// Encrypted seq 0.
	p := valid()
	p.Seq = 0
	if _, err := EncodePacket(p, key); err == nil {
		t.Fatal("EncodePacket accepted seq 0 on encrypted channel")
	}
	// Oversized plaintext 1155.
	p = valid()
	p.Payload = make([]byte, 1155)
	if _, err := EncodePacket(p, key); err == nil {
		t.Fatal("EncodePacket accepted 1155-byte plaintext")
	}
	// Max plaintext 1154 fits exactly.
	p = valid()
	p.Payload = make([]byte, 1154)
	wire, err := EncodePacket(p, key)
	if err != nil {
		t.Fatalf("EncodePacket rejected 1154-byte plaintext: %v", err)
	}
	if len(wire) != MaxDatagramBytes {
		t.Fatalf("max datagram len = %d, want %d", len(wire), MaxDatagramBytes)
	}
	// Handshake through EncodePacket requires seq 0 and 49-byte payload.
	hs := Packet{Channel: ChannelHandshake, SessionID: sid, Payload: make([]byte, 49)}
	if _, err := EncodePacket(hs, nil); err != nil {
		t.Fatalf("EncodePacket handshake: %v", err)
	}
	hs.Seq = 1
	if _, err := EncodePacket(hs, nil); err == nil {
		t.Fatal("EncodePacket accepted handshake seq 1")
	}
	hs.Seq = 0
	hs.Payload = make([]byte, 48)
	if _, err := EncodePacket(hs, nil); err == nil {
		t.Fatal("EncodePacket accepted 48-byte handshake payload")
	}
}

func TestDecodePacketFailures(t *testing.T) {
	sid := testSessionID(t)
	key := testKey(9)
	plain := []byte("payload-data-123")
	wire, err := EncodePacket(Packet{
		Channel:   ChannelInput,
		Flags:     0,
		SessionID: sid,
		Seq:       7,
		Payload:   plain,
	}, key)
	if err != nil {
		t.Fatal(err)
	}

	// Wrong key.
	wrongKey := testKey(10)
	if _, err := DecodePacket(wire, wrongKey); err == nil {
		t.Fatal("DecodePacket accepted wrong key")
	}
	// Bad key lengths.
	for _, n := range []int{0, 16, 31, 33} {
		if _, err := DecodePacket(wire, make([]byte, n)); err == nil {
			t.Fatalf("DecodePacket accepted key len %d", n)
		}
	}
	// Tamper ciphertext.
	tampered := append([]byte{}, wire...)
	tampered[len(tampered)-1] ^= 0x01
	if _, err := DecodePacket(tampered, key); err == nil {
		t.Fatal("DecodePacket accepted tampered ciphertext/tag")
	}
	// Flip every byte of the ciphertext in turn.
	for i := HeaderSize; i < len(wire); i++ {
		tampered = append([]byte{}, wire...)
		tampered[i] ^= 0x80
		if _, err := DecodePacket(tampered, key); err == nil {
			t.Fatalf("DecodePacket accepted tampered byte %d", i)
		}
	}
	// Tamper AAD header fields (flags, session id, seq, channel).
	aadTampers := []func([]byte){
		func(b []byte) { b[3] ^= 0x01 },
		func(b []byte) { b[4] ^= 0x01 },
		func(b []byte) { b[20] ^= 0x01 },
		func(b []byte) { b[2] = ChannelVideo },
	}
	for i, mut := range aadTampers {
		tampered = append([]byte{}, wire...)
		mut(tampered)
		if _, err := DecodePacket(tampered, key); err == nil {
			t.Fatalf("DecodePacket accepted AAD tamper %d", i)
		}
	}
	// Header payload_len mismatch.
	tampered = append([]byte{}, wire...)
	binary.BigEndian.PutUint16(tampered[28:30], uint16(len(plain)+17))
	if _, err := DecodePacket(tampered, key); err == nil {
		t.Fatal("DecodePacket accepted payload_len mismatch")
	}
	// Truncated ciphertext shorter than tag.
	tampered = wire[:HeaderSize+8]
	binary.BigEndian.PutUint16(tampered[28:30], 8)
	if _, err := DecodePacket(tampered, key); err == nil {
		t.Fatal("DecodePacket accepted ciphertext shorter than GCM tag")
	}
	// Encrypted seq 0: construct header with seq 0 and valid length.
	tampered = append([]byte{}, wire...)
	binary.BigEndian.PutUint64(tampered[20:28], 0)
	if _, err := DecodePacket(tampered, key); err == nil {
		t.Fatal("DecodePacket accepted encrypted seq 0")
	}
	// More than MaxDatagramBytes.
	big := make([]byte, MaxDatagramBytes+1)
	copy(big, wire)
	if _, err := DecodePacket(big, key); err == nil {
		t.Fatal("DecodePacket accepted datagram > 1200")
	}
}

func TestDecodePacketNonceDependsOnSeq(t *testing.T) {
	sid := testSessionID(t)
	key := testKey(2)
	plain := []byte("same plaintext")
	a, err := EncodePacket(Packet{Channel: ChannelVideo, SessionID: sid, Seq: 1, Payload: plain}, key)
	if err != nil {
		t.Fatal(err)
	}
	b, err := EncodePacket(Packet{Channel: ChannelVideo, SessionID: sid, Seq: 2, Payload: plain}, key)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(a[HeaderSize:], b[HeaderSize:]) {
		t.Fatal("ciphertexts for different seq must differ")
	}
	// Decoding b with a's header (swapped seq) must fail auth.
	swapped := append([]byte{}, b...)
	copy(swapped[20:28], a[20:28])
	if _, err := DecodePacket(swapped, key); err == nil {
		t.Fatal("DecodePacket accepted mismatched seq/nonce")
	}
}

func TestHeaderOf(t *testing.T) {
	sid := testSessionID(t)
	wire, err := EncodePacket(Packet{Channel: ChannelFeedback, SessionID: sid, Seq: 3, Payload: []byte("z")}, testKey(1))
	if err != nil {
		t.Fatal(err)
	}
	ch, gotSID, err := HeaderOf(wire)
	if err != nil {
		t.Fatalf("HeaderOf: %v", err)
	}
	if ch != ChannelFeedback || gotSID != sid {
		t.Fatalf("HeaderOf = (%d, %x), want (%d, %x)", ch, gotSID, ChannelFeedback, sid)
	}
	// No crypto: any keyless header with matching len works.
	if _, _, err := HeaderOf(wire); err != nil {
		t.Fatalf("HeaderOf standalone: %v", err)
	}

	badCases := map[string]func() []byte{
		"empty":   func() []byte { return nil },
		"short":   func() []byte { return make([]byte, HeaderSize-1) },
		"magic":   func() []byte { b := append([]byte{}, wire...); b[0] = 0x52; return b },
		"version": func() []byte { b := append([]byte{}, wire...); b[1] = 2; return b },
		"channel": func() []byte { b := append([]byte{}, wire...); b[2] = 5; return b },
		"lenHi": func() []byte {
			b := append([]byte{}, wire...)
			binary.BigEndian.PutUint16(b[28:30], uint16(len(b)-HeaderSize+1))
			return b
		},
		"lenLo": func() []byte {
			b := append([]byte{}, wire...)
			binary.BigEndian.PutUint16(b[28:30], uint16(len(b)-HeaderSize-1))
			return b
		},
		"trailing":  func() []byte { return append(append([]byte{}, wire...), 0) },
		"truncated": func() []byte { return wire[:len(wire)-1] },
		"oversize": func() []byte {
			b := make([]byte, MaxDatagramBytes+1)
			copy(b, wire)
			binary.BigEndian.PutUint16(b[28:30], uint16(len(b)-HeaderSize))
			return b
		},
	}
	for name, build := range badCases {
		if _, _, err := HeaderOf(build()); err == nil {
			t.Fatalf("HeaderOf accepted malformed case %q", name)
		}
	}
}

func TestHandshakeEncodeDecode(t *testing.T) {
	sid := testSessionID(t)
	secret := testSecret()
	clientNonce, _ := testNonces()
	payload, err := NewHelloPayload(sid, secret, clientNonce)
	if err != nil {
		t.Fatal(err)
	}
	wire, err := EncodeHandshake(sid, payload)
	if err != nil {
		t.Fatalf("EncodeHandshake: %v", err)
	}
	if len(wire) != HeaderSize+49 {
		t.Fatalf("handshake wire len = %d, want %d", len(wire), HeaderSize+49)
	}
	if wire[2] != ChannelHandshake {
		t.Fatalf("channel = %d, want 0", wire[2])
	}
	if binary.BigEndian.Uint64(wire[20:28]) != 0 {
		t.Fatal("handshake seq must be 0")
	}
	if !bytes.Equal(wire[HeaderSize:], payload) {
		t.Fatal("handshake payload must be plaintext")
	}
	p, err := DecodePacket(wire, nil)
	if err != nil {
		t.Fatalf("DecodePacket handshake: %v", err)
	}
	if p.Channel != ChannelHandshake || p.Seq != 0 || p.SessionID != sid {
		t.Fatalf("decoded handshake header mismatch: %+v", p)
	}
	if !bytes.Equal(p.Payload, payload) {
		t.Fatal("decoded handshake payload mismatch")
	}
	got, err := VerifyHelloPayload(p.SessionID, secret, p.Payload)
	if err != nil || got != clientNonce {
		t.Fatalf("VerifyHelloPayload after wire roundtrip: nonce=%x err=%v", got, err)
	}

	// Wrong payload sizes.
	for _, n := range []int{0, 48, 50, 65} {
		if _, err := EncodeHandshake(sid, make([]byte, n)); err == nil {
			t.Fatalf("EncodeHandshake accepted payload len %d", n)
		}
	}
	// Handshake seq != 0 rejected on decode.
	bad := append([]byte{}, wire...)
	binary.BigEndian.PutUint64(bad[20:28], 1)
	if _, err := DecodePacket(bad, nil); err == nil {
		t.Fatal("DecodePacket accepted handshake seq 1")
	}
	// Handshake payload length mismatch rejected even when header is consistent.
	short := append([]byte{}, wire[:HeaderSize+48]...)
	binary.BigEndian.PutUint16(short[28:30], 48)
	if _, err := DecodePacket(short, nil); err == nil {
		t.Fatal("DecodePacket accepted 48-byte handshake payload")
	}
	long := append(append([]byte{}, wire...), payload[0])
	binary.BigEndian.PutUint16(long[28:30], 50)
	if _, err := DecodePacket(long, nil); err == nil {
		t.Fatal("DecodePacket accepted 50-byte handshake payload")
	}
}

func TestReplayWindowMonotonicAndOutOfOrder(t *testing.T) {
	w := NewReplayWindow()
	if w.Allow(0) {
		t.Fatal("Allow(0) must be false")
	}
	// Out-of-order within window before any large jump.
	if !w.Allow(1) {
		t.Fatal("seq 1 rejected")
	}
	if w.Allow(1) {
		t.Fatal("duplicate seq 1 accepted")
	}
	if !w.Allow(5) {
		t.Fatal("seq 5 rejected")
	}
	if !w.Allow(3) {
		t.Fatal("out-of-order seq 3 rejected")
	}
	if w.Allow(3) {
		t.Fatal("duplicate seq 3 accepted")
	}
	if !w.Allow(4) {
		t.Fatal("out-of-order seq 4 rejected")
	}
	if !w.Allow(2) {
		t.Fatal("out-of-order seq 2 rejected")
	}
	if w.Allow(2) {
		t.Fatal("duplicate seq 2 accepted")
	}
	// Monotonic progression.
	for seq := uint64(6); seq <= 2000; seq++ {
		if !w.Allow(seq) {
			t.Fatalf("monotonic seq %d rejected", seq)
		}
		if w.Allow(seq) {
			t.Fatalf("duplicate seq %d accepted", seq)
		}
	}
}

func TestReplayWindowBoundary(t *testing.T) {
	w := NewReplayWindow()
	const maxSeq = uint64(5000)
	if !w.Allow(maxSeq) {
		t.Fatal("initial jump rejected")
	}
	// Oldest in-window: maxSeq - 1023.
	oldest := maxSeq - 1023
	if oldest == 0 {
		t.Fatal("test setup: oldest must be > 0")
	}
	if !w.Allow(oldest) {
		t.Fatalf("seq at window boundary (%d) rejected", oldest)
	}
	if w.Allow(oldest) {
		t.Fatalf("duplicate boundary seq %d accepted", oldest)
	}
	// Too old: maxSeq - 1024.
	tooOld := maxSeq - 1024
	if w.Allow(tooOld) {
		t.Fatalf("too-old seq %d accepted", tooOld)
	}
	if w.Allow(tooOld) {
		t.Fatalf("too-old seq %d accepted twice", tooOld)
	}
	// Advance maxSeq by 1: now 5001-1024 = 3977 is out.
	if !w.Allow(maxSeq + 1) {
		t.Fatal("seq maxSeq+1 rejected")
	}
	if w.Allow(oldest) {
		t.Fatalf("seq %d still in window after shift", oldest)
	}
	if !w.Allow(oldest + 1) {
		t.Fatalf("seq %d rejected after shift", oldest+1)
	}
	// seq right below previous max remains valid out of order? no, it was
	// already marked duplicate.
	if w.Allow(maxSeq) {
		t.Fatal("duplicate previous max accepted")
	}
	// Huge jump clears window.
	if !w.Allow(1_000_000) {
		t.Fatal("large jump rejected")
	}
	if w.Allow(998_000) {
		t.Fatal("old seq accepted after huge jump")
	}
	if w.Allow(1_000_000) {
		t.Fatal("duplicate after huge jump accepted")
	}
	if !w.Allow(1_000_000 - 1023) {
		t.Fatal("window edge after huge jump rejected")
	}
	if w.Allow(1_000_000 - 1024) {
		t.Fatal("too-old seq accepted after huge jump")
	}
}

func TestReplayWindowShiftCrossWord(t *testing.T) {
	// Exercise shift amounts crossing 64-bit word boundaries.
	w := NewReplayWindow()
	if !w.Allow(100) {
		t.Fatal("seq 100 rejected")
	}
	// Advance by 65 bits; seq 100 should now be at age 65, still in window.
	if !w.Allow(165) {
		t.Fatal("seq 165 rejected")
	}
	if w.Allow(100) {
		t.Fatal("seq 100 duplicate accepted")
	}
	if !w.Allow(99) {
		t.Fatalf("seq 99 (age 66) rejected")
	}
	// Fresh window, verify precise boundary at age 1023 after a shift of 63.
	w2 := NewReplayWindow()
	if !w2.Allow(1) {
		t.Fatal("seq 1 rejected")
	}
	if !w2.Allow(64) {
		t.Fatal("seq 64 rejected")
	}
	// seq 1 is now age 63 -> in window.
	if w2.Allow(1) {
		t.Fatal("seq 1 duplicate accepted")
	}
	if !w2.Allow(2) {
		t.Fatal("seq 2 (age 62) rejected")
	}
	// maxSeq-age=1023 boundary with maxSeq seeded high.
	w3 := NewReplayWindow()
	if !w3.Allow(5000) {
		t.Fatal("seq 5000 rejected")
	}
	if !w3.Allow(5000 - 1023) {
		t.Fatal("seq 5000-1023 rejected")
	}
	if w3.Allow(5000 - 1023) {
		t.Fatal("duplicate 5000-1023 accepted")
	}
}

func TestReplayWindowConcurrent(t *testing.T) {
	w := NewReplayWindow()
	const workers = 16
	const perWorker = 64
	// Disjoint ranges span 1..1024, so no seq can fall out of the window no
	// matter how goroutines interleave: every seq is accepted exactly once.
	const total = workers * perWorker
	var accepted atomic.Int64
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := range workers {
		go func(worker int) {
			defer wg.Done()
			local := 0
			base := uint64(worker*perWorker) + 1
			for j := range perWorker {
				if w.Allow(base + uint64(j)) {
					local++
				}
			}
			accepted.Add(int64(local))
		}(i)
	}
	wg.Wait()
	if got := accepted.Load(); got != total {
		t.Fatalf("accepted %d unique sequences, want %d", got, total)
	}
	// Re-feeding every sequence must now be denied (duplicates or too old).
	for i := 1; i <= total; i++ {
		if w.Allow(uint64(i)) {
			t.Fatalf("replayed seq %d accepted after concurrent pass", i)
		}
	}
}
