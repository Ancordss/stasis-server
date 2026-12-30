package transport

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"testing"
)

func testSessionID(t *testing.T) [16]byte {
	t.Helper()
	id, err := SessionIDFromString("123e4567-e89b-12d3-a456-426614174000")
	if err != nil {
		t.Fatalf("SessionIDFromString: %v", err)
	}
	return id
}

func testSecret() []byte {
	secret := make([]byte, 32)
	for i := range secret {
		secret[i] = byte(0x40 + i)
	}
	return secret
}

func testNonces() (client, server [16]byte) {
	for i := range 16 {
		client[i] = byte(0x10 + i)
		server[i] = byte(0x80 + i)
	}
	return client, server
}

func TestAcceptPayloadRoundtrip(t *testing.T) {
	sid := testSessionID(t)
	secret := testSecret()
	clientNonce, serverNonce := testNonces()

	payload, err := NewAcceptPayload(sid, secret, clientNonce, serverNonce)
	if err != nil {
		t.Fatalf("NewAcceptPayload: %v", err)
	}
	if len(payload) != 49 {
		t.Fatalf("ACCEPT payload len = %d, want 49", len(payload))
	}
	if payload[0] != 2 {
		t.Fatalf("ACCEPT type = %d, want 2", payload[0])
	}
	if !bytes.Equal(payload[1:17], serverNonce[:]) {
		t.Fatal("ACCEPT nonce field does not match server nonce")
	}
	if want := manualAcceptHMAC(secret, sid, clientNonce, serverNonce); !bytes.Equal(payload[17:49], want) {
		t.Fatalf("ACCEPT HMAC = %x, want %x", payload[17:49], want)
	}
	gotServer, err := VerifyAcceptPayload(sid, secret, clientNonce, payload)
	if err != nil {
		t.Fatalf("VerifyAcceptPayload: %v", err)
	}
	if gotServer != serverNonce {
		t.Fatalf("VerifyAcceptPayload server nonce = %x, want %x", gotServer, serverNonce)
	}
}

func TestAcceptPayloadFailures(t *testing.T) {
	sid := testSessionID(t)
	secret := testSecret()
	clientNonce, serverNonce := testNonces()
	payload, err := NewAcceptPayload(sid, secret, clientNonce, serverNonce)
	if err != nil {
		t.Fatal(err)
	}

	// Wrong secret.
	wrongSecret := append([]byte{}, secret...)
	wrongSecret[31] ^= 0xff
	if _, err := VerifyAcceptPayload(sid, wrongSecret, clientNonce, payload); err == nil {
		t.Fatal("VerifyAcceptPayload accepted wrong secret")
	}
	// Wrong secret length.
	for _, n := range []int{0, 31, 33} {
		if _, err := VerifyAcceptPayload(sid, make([]byte, n), clientNonce, payload); err == nil {
			t.Fatalf("VerifyAcceptPayload accepted secret len %d", n)
		}
		if _, err := NewAcceptPayload(sid, make([]byte, n), clientNonce, serverNonce); err == nil {
			t.Fatalf("NewAcceptPayload accepted secret len %d", n)
		}
	}
	// Wrong client nonce.
	wrongClient := clientNonce
	wrongClient[7] ^= 0x01
	if _, err := VerifyAcceptPayload(sid, secret, wrongClient, payload); err == nil {
		t.Fatal("VerifyAcceptPayload accepted wrong client nonce")
	}
	// Wrong session ID.
	wrongSID := sid
	wrongSID[15] ^= 0x01
	if _, err := VerifyAcceptPayload(wrongSID, secret, clientNonce, payload); err == nil {
		t.Fatal("VerifyAcceptPayload accepted wrong session ID")
	}
	// Wrong type (HELLO type).
	helloType := append([]byte{}, payload...)
	helloType[0] = 1
	if _, err := VerifyAcceptPayload(sid, secret, clientNonce, helloType); err == nil {
		t.Fatal("VerifyAcceptPayload accepted HELLO type")
	}
	// Tampered nonce and HMAC.
	tampered := append([]byte{}, payload...)
	tampered[1] ^= 0x01
	if _, err := VerifyAcceptPayload(sid, secret, clientNonce, tampered); err == nil {
		t.Fatal("VerifyAcceptPayload accepted tampered server nonce")
	}
	tampered = append([]byte{}, payload...)
	tampered[17] ^= 0x01
	if _, err := VerifyAcceptPayload(sid, secret, clientNonce, tampered); err == nil {
		t.Fatal("VerifyAcceptPayload accepted tampered HMAC")
	}
	// Wrong lengths.
	for _, n := range []int{0, 1, 16, 48, 50, 65} {
		if _, err := VerifyAcceptPayload(sid, secret, clientNonce, make([]byte, n)); err == nil {
			t.Fatalf("VerifyAcceptPayload accepted payload len %d", n)
		}
	}
	// VerifyHelloPayload must reject ACCEPT payload and vice versa.
	if _, err := VerifyHelloPayload(sid, secret, payload); err == nil {
		t.Fatal("VerifyHelloPayload accepted ACCEPT payload")
	}
	hello, err := NewHelloPayload(sid, secret, clientNonce)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyAcceptPayload(sid, secret, clientNonce, hello); err == nil {
		t.Fatal("VerifyAcceptPayload accepted HELLO payload")
	}
}

// manualHKDF32 computes HKDF-SHA256 output of 32 bytes directly from RFC 5869
// primitives so the test is independent of crypto/hkdf behavior.
func manualHKDF32(secret, salt []byte, info string) []byte {
	extract := hmac.New(sha256.New, salt)
	extract.Write(secret)
	prk := extract.Sum(nil)

	expand := hmac.New(sha256.New, prk)
	expand.Write([]byte(info))
	expand.Write([]byte{0x01})
	return expand.Sum(nil)
}

func manualHelloHMAC(secret []byte, sessionID, clientNonce [16]byte) []byte {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte("stasis/udp/v1/hello"))
	mac.Write(sessionID[:])
	mac.Write(clientNonce[:])
	return mac.Sum(nil)
}

func manualAcceptHMAC(secret []byte, sessionID, clientNonce, serverNonce [16]byte) []byte {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte("stasis/udp/v1/accept"))
	mac.Write(sessionID[:])
	mac.Write(clientNonce[:])
	mac.Write(serverNonce[:])
	return mac.Sum(nil)
}

func TestSessionIDFromString(t *testing.T) {
	want, _ := hex.DecodeString("123e4567e89b12d3a456426614174000")
	cases := []string{
		"123e4567-e89b-12d3-a456-426614174000",
		"123e4567e89b12d3a456426614174000",
		"123E4567-E89B-12D3-A456-426614174000",
	}
	for _, s := range cases {
		got, err := SessionIDFromString(s)
		if err != nil {
			t.Fatalf("SessionIDFromString(%q): %v", s, err)
		}
		if !bytes.Equal(got[:], want) {
			t.Fatalf("SessionIDFromString(%q) = %x, want %x", s, got, want)
		}
	}
	bad := []string{
		"",
		"123e4567-e89b-12d3-a456-42661417400",   // too short
		"123e4567-e89b-12d3-a456-4266141740000", // too long
		"123e4567e89b-12d3-a456-426614174000",   // misplaced hyphen
		"123e4567-e89b-12d3-a456_426614174000",  // wrong separator
		"123e4567-e89b-12d3-a456-42661417400g",  // non-hex
	}
	for _, s := range bad {
		if _, err := SessionIDFromString(s); err == nil {
			t.Fatalf("SessionIDFromString(%q) succeeded, want error", s)
		}
	}
}

func TestDeriveKeys(t *testing.T) {
	secret := testSecret()
	clientNonce, serverNonce := testNonces()

	keys, err := DeriveKeys(secret, clientNonce, serverNonce)
	if err != nil {
		t.Fatalf("DeriveKeys: %v", err)
	}
	all := []struct {
		name string
		key  []byte
		info string
	}{
		{"S2CVideo", keys.S2CVideo, "stasis/udp/v1/s2c/video"},
		{"S2CAudio", keys.S2CAudio, "stasis/udp/v1/s2c/audio"},
		{"S2CFeedback", keys.S2CFeedback, "stasis/udp/v1/s2c/feedback"},
		{"C2SInput", keys.C2SInput, "stasis/udp/v1/c2s/input"},
		{"C2SFeedback", keys.C2SFeedback, "stasis/udp/v1/c2s/feedback"},
	}
	for _, tc := range all {
		if tc.key == nil {
			t.Fatalf("%s key is nil", tc.name)
		}
		if len(tc.key) != 32 {
			t.Fatalf("%s key length = %d, want 32", tc.name, len(tc.key))
		}
		want := manualHKDF32(secret, append(append([]byte{}, clientNonce[:]...), serverNonce[:]...), tc.info)
		if !bytes.Equal(tc.key, want) {
			t.Fatalf("%s key = %x, want %x", tc.name, tc.key, want)
		}
	}
	// s2c feedback is a distinct derivation from legacy keys.
	if bytes.Equal(keys.S2CFeedback, keys.S2CVideo) || bytes.Equal(keys.S2CFeedback, keys.C2SFeedback) {
		t.Fatal("feedback keys must be distinct from other keys")
	}
	// Pairwise distinct.
	for i := range all {
		for j := i + 1; j < len(all); j++ {
			if bytes.Equal(all[i].key, all[j].key) {
				t.Fatalf("%s and %s keys are equal", all[i].name, all[j].name)
			}
		}
	}
	// Deterministic.
	again, err := DeriveKeys(secret, clientNonce, serverNonce)
	if err != nil {
		t.Fatalf("DeriveKeys second call: %v", err)
	}
	if !bytes.Equal(again.S2CVideo, keys.S2CVideo) || !bytes.Equal(again.C2SFeedback, keys.C2SFeedback) {
		t.Fatal("DeriveKeys is not deterministic")
	}
}

func TestDeriveKeysKnownVector(t *testing.T) {
	secret := make([]byte, 32)
	client := make([]byte, 16)
	server := make([]byte, 16)
	for i := range secret {
		secret[i] = byte(i)
	}
	for i := range client {
		client[i] = byte(i)
		server[i] = byte(i + 16)
	}
	keys, err := DeriveKeys(secret, [16]byte(client), [16]byte(server))
	if err != nil {
		t.Fatalf("DeriveKeys: %v", err)
	}
	// Expected values computed from RFC 5869 HKDF-SHA256 over the documented
	// info strings; derived independently by manualHKDF32.
	salt := append(append([]byte{}, client...), server...)
	checks := []struct {
		got  []byte
		info string
	}{
		{keys.S2CVideo, "stasis/udp/v1/s2c/video"},
		{keys.S2CAudio, "stasis/udp/v1/s2c/audio"},
		{keys.S2CFeedback, "stasis/udp/v1/s2c/feedback"},
		{keys.C2SInput, "stasis/udp/v1/c2s/input"},
		{keys.C2SFeedback, "stasis/udp/v1/c2s/feedback"},
	}
	for _, c := range checks {
		if want := manualHKDF32(secret, salt, c.info); !bytes.Equal(c.got, want) {
			t.Fatalf("%s = %x, want %x", c.info, c.got, want)
		}
	}
}

func TestDeriveKeysErrorsAndNonceSensitivity(t *testing.T) {
	client, server := testNonces()
	for _, n := range []int{0, 31, 33, 64} {
		if _, err := DeriveKeys(make([]byte, n), client, server); err == nil {
			t.Fatalf("DeriveKeys with secret len %d succeeded, want error", n)
		}
	}
	secret := testSecret()
	base, err := DeriveKeys(secret, client, server)
	if err != nil {
		t.Fatal(err)
	}
	altClient := client
	altClient[0] ^= 1
	altServer := server
	altServer[15] ^= 1
	for name, pair := range map[string][2][16]byte{
		"client": {altClient, server},
		"server": {client, altServer},
	} {
		k, err := DeriveKeys(secret, pair[0], pair[1])
		if err != nil {
			t.Fatalf("%s nonce change: %v", name, err)
		}
		if bytes.Equal(k.S2CVideo, base.S2CVideo) ||
			bytes.Equal(k.S2CAudio, base.S2CAudio) ||
			bytes.Equal(k.S2CFeedback, base.S2CFeedback) ||
			bytes.Equal(k.C2SInput, base.C2SInput) ||
			bytes.Equal(k.C2SFeedback, base.C2SFeedback) {
			t.Fatalf("changing %s nonce left a key unchanged", name)
		}
	}
	// Swapping nonces changes the salt order.
	swapped, err := DeriveKeys(secret, server, client)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(swapped.S2CVideo, base.S2CVideo) {
		t.Fatal("swapping client and server nonces must change derived keys")
	}
}

func TestHelloPayloadRoundtrip(t *testing.T) {
	sid := testSessionID(t)
	secret := testSecret()
	clientNonce, _ := testNonces()

	payload, err := NewHelloPayload(sid, secret, clientNonce)
	if err != nil {
		t.Fatalf("NewHelloPayload: %v", err)
	}
	if len(payload) != 49 {
		t.Fatalf("HELLO payload len = %d, want 49", len(payload))
	}
	if payload[0] != 1 {
		t.Fatalf("HELLO type = %d, want 1", payload[0])
	}
	if !bytes.Equal(payload[1:17], clientNonce[:]) {
		t.Fatal("HELLO nonce field does not match client nonce")
	}
	if want := manualHelloHMAC(secret, sid, clientNonce); !bytes.Equal(payload[17:49], want) {
		t.Fatalf("HELLO HMAC = %x, want %x", payload[17:49], want)
	}
	got, err := VerifyHelloPayload(sid, secret, payload)
	if err != nil {
		t.Fatalf("VerifyHelloPayload: %v", err)
	}
	if got != clientNonce {
		t.Fatalf("VerifyHelloPayload nonce = %x, want %x", got, clientNonce)
	}
}

func TestHelloPayloadFailures(t *testing.T) {
	sid := testSessionID(t)
	secret := testSecret()
	clientNonce, _ := testNonces()
	payload, err := NewHelloPayload(sid, secret, clientNonce)
	if err != nil {
		t.Fatal(err)
	}

	// Wrong secret.
	wrongSecret := append([]byte{}, secret...)
	wrongSecret[0] ^= 0xff
	if _, err := VerifyHelloPayload(sid, wrongSecret, payload); err == nil {
		t.Fatal("VerifyHelloPayload accepted wrong secret")
	}
	// Wrong secret length.
	if _, err := VerifyHelloPayload(sid, secret[:31], payload); err == nil {
		t.Fatal("VerifyHelloPayload accepted 31-byte secret")
	}
	if _, err := VerifyHelloPayload(sid, secret, payload); err != nil {
		t.Fatalf("VerifyHelloPayload sanity: %v", err)
	}
	for _, n := range []int{0, 31, 33} {
		if _, err := NewHelloPayload(sid, make([]byte, n), clientNonce); err == nil {
			t.Fatalf("NewHelloPayload accepted secret len %d", n)
		}
	}
	// Wrong session ID.
	wrongSID := sid
	wrongSID[0] ^= 0x01
	if _, err := VerifyHelloPayload(wrongSID, secret, payload); err == nil {
		t.Fatal("VerifyHelloPayload accepted wrong session ID")
	}
	// Wrong type.
	acceptType := append([]byte{}, payload...)
	acceptType[0] = 2
	if _, err := VerifyHelloPayload(sid, secret, acceptType); err == nil {
		t.Fatal("VerifyHelloPayload accepted ACCEPT type")
	}
	// Tampered nonce.
	tampered := append([]byte{}, payload...)
	tampered[1] ^= 0x01
	if _, err := VerifyHelloPayload(sid, secret, tampered); err == nil {
		t.Fatal("VerifyHelloPayload accepted tampered nonce")
	}
	// Tampered HMAC.
	tampered = append([]byte{}, payload...)
	tampered[49-1] ^= 0x80
	if _, err := VerifyHelloPayload(sid, secret, tampered); err == nil {
		t.Fatal("VerifyHelloPayload accepted tampered HMAC")
	}
	// Wrong lengths.
	for _, n := range []int{0, 1, 17, 48, 50, 65} {
		if _, err := VerifyHelloPayload(sid, secret, make([]byte, n)); err == nil {
			t.Fatalf("VerifyHelloPayload accepted payload len %d", n)
		}
	}
}
