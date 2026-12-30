package transport

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
)

const (
	handshakeTypeHello  byte = 1
	handshakeTypeAccept byte = 2

	hmacSize = 32

	infoHello  = "stasis/udp/v1/hello"
	infoAccept = "stasis/udp/v1/accept"
)

var (
	errSecretSize      = errors.New("transport: session secret must be 32 bytes")
	errHandshakeLength = errors.New("transport: handshake payload must be 49 bytes")
	errHandshakeType   = errors.New("transport: invalid handshake type")
	errHandshakeHMAC   = errors.New("transport: invalid handshake HMAC")
)

func helloHMAC(secret []byte, sessionID [16]byte, clientNonce [16]byte) []byte {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(infoHello))
	mac.Write(sessionID[:])
	mac.Write(clientNonce[:])
	return mac.Sum(nil)
}

func acceptHMAC(secret []byte, sessionID [16]byte, clientNonce, serverNonce [16]byte) []byte {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(infoAccept))
	mac.Write(sessionID[:])
	mac.Write(clientNonce[:])
	mac.Write(serverNonce[:])
	return mac.Sum(nil)
}

func buildHandshakePayload(typ byte, nonce [16]byte, tag []byte) []byte {
	out := make([]byte, handshakePayloadSize)
	out[0] = typ
	copy(out[1:17], nonce[:])
	copy(out[17:49], tag)
	return out
}

// NewHelloPayload builds a 49-byte HELLO handshake payload with the given
// client nonce.
func NewHelloPayload(sessionID [16]byte, secret []byte, clientNonce [16]byte) ([]byte, error) {
	if len(secret) != secretSize {
		return nil, errSecretSize
	}
	tag := helloHMAC(secret, sessionID, clientNonce)
	return buildHandshakePayload(handshakeTypeHello, clientNonce, tag), nil
}

// VerifyHelloPayload validates a HELLO payload and returns its client nonce.
func VerifyHelloPayload(sessionID [16]byte, secret []byte, payload []byte) (clientNonce [16]byte, err error) {
	if len(secret) != secretSize {
		return clientNonce, errSecretSize
	}
	if len(payload) != handshakePayloadSize {
		return clientNonce, errHandshakeLength
	}
	if payload[0] != handshakeTypeHello {
		return clientNonce, errHandshakeType
	}
	copy(clientNonce[:], payload[1:17])
	expected := helloHMAC(secret, sessionID, clientNonce)
	if subtle.ConstantTimeCompare(payload[17:49], expected) != 1 {
		return [16]byte{}, errHandshakeHMAC
	}
	return clientNonce, nil
}

// NewAcceptPayload builds a 49-byte ACCEPT handshake payload carrying the
// server nonce and authenticating both nonces.
func NewAcceptPayload(sessionID [16]byte, secret []byte, clientNonce, serverNonce [16]byte) ([]byte, error) {
	if len(secret) != secretSize {
		return nil, errSecretSize
	}
	tag := acceptHMAC(secret, sessionID, clientNonce, serverNonce)
	return buildHandshakePayload(handshakeTypeAccept, serverNonce, tag), nil
}

// VerifyAcceptPayload validates a 49-byte ACCEPT payload using the caller's
// client nonce and returns the server nonce. The payload layout is
// [type=2][serverNonce 16][hmac 32].
func VerifyAcceptPayload(sessionID [16]byte, secret []byte, clientNonce [16]byte, payload []byte) (serverNonce [16]byte, err error) {
	if len(secret) != secretSize {
		return serverNonce, errSecretSize
	}
	if len(payload) != handshakePayloadSize {
		return serverNonce, errHandshakeLength
	}
	if payload[0] != handshakeTypeAccept {
		return serverNonce, errHandshakeType
	}
	copy(serverNonce[:], payload[1:17])
	expected := acceptHMAC(secret, sessionID, clientNonce, serverNonce)
	if subtle.ConstantTimeCompare(payload[17:49], expected) != 1 {
		return [16]byte{}, errHandshakeHMAC
	}
	return serverNonce, nil
}
