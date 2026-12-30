package transport

import (
	"crypto/hkdf"
	"crypto/sha256"
	"errors"
)

const (
	// SecretSize is the required length of the session secret in bytes.
	secretSize = 32
	// KeySize is the length of every derived channel key in bytes.
	KeySize = 32
)

// Keys holds the per-channel symmetric keys derived from the session secret
// and the handshake nonces. Every slice is 32 bytes and non-nil.
type Keys struct {
	S2CVideo    []byte
	S2CAudio    []byte
	S2CFeedback []byte
	C2SInput    []byte
	C2SFeedback []byte
}

const (
	infoS2CVideo    = "stasis/udp/v1/s2c/video"
	infoS2CAudio    = "stasis/udp/v1/s2c/audio"
	infoS2CFeedback = "stasis/udp/v1/s2c/feedback"
	infoC2SInput    = "stasis/udp/v1/c2s/input"
	infoC2SFeedback = "stasis/udp/v1/c2s/feedback"
)

// DeriveKeys derives the five channel keys using HKDF-SHA256 with
// IKM=secret and salt=clientNonce||serverNonce.
func DeriveKeys(secret []byte, clientNonce, serverNonce [16]byte) (Keys, error) {
	if len(secret) != secretSize {
		return Keys{}, errors.New("transport: session secret must be 32 bytes")
	}
	salt := make([]byte, 0, 32)
	salt = append(salt, clientNonce[:]...)
	salt = append(salt, serverNonce[:]...)

	derive := func(info string) ([]byte, error) {
		key, err := hkdf.Key(sha256.New, secret, salt, info, KeySize)
		if err != nil {
			return nil, err
		}
		if key == nil {
			key = make([]byte, KeySize)
		}
		return key, nil
	}

	var (
		k   Keys
		err error
	)
	if k.S2CVideo, err = derive(infoS2CVideo); err != nil {
		return Keys{}, err
	}
	if k.S2CAudio, err = derive(infoS2CAudio); err != nil {
		return Keys{}, err
	}
	if k.S2CFeedback, err = derive(infoS2CFeedback); err != nil {
		return Keys{}, err
	}
	if k.C2SInput, err = derive(infoC2SInput); err != nil {
		return Keys{}, err
	}
	if k.C2SFeedback, err = derive(infoC2SFeedback); err != nil {
		return Keys{}, err
	}
	return k, nil
}
