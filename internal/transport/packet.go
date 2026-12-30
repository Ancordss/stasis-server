package transport

import (
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"strings"
)

const (
	Magic            byte = 0x53
	Version          byte = 1
	HeaderSize            = 30
	MaxDatagramBytes      = 1200

	ChannelHandshake byte = 0
	ChannelVideo     byte = 1
	ChannelAudio     byte = 2
	ChannelInput     byte = 3
	ChannelFeedback  byte = 4

	// gcmTagSize is the AES-GCM tag appended to every encrypted payload.
	gcmTagSize = 16
	// maxPlaintext is the largest plaintext that fits in one datagram:
	// MaxDatagramBytes - HeaderSize - gcmTagSize.
	maxPlaintext = MaxDatagramBytes - HeaderSize - gcmTagSize
	// handshakePayloadSize is the fixed handshake payload length.
	handshakePayloadSize = 49
)

var (
	errShortDatagram = errors.New("transport: datagram shorter than header")
	errBadMagic      = errors.New("transport: invalid magic")
	errBadVersion    = errors.New("transport: invalid version")
	errBadChannel    = errors.New("transport: invalid channel")
	errBadLength     = errors.New("transport: invalid payload length")
	errTooLarge      = errors.New("transport: datagram exceeds maximum size")
	errHandshakeSeq  = errors.New("transport: handshake sequence must be zero")
	errMediaSeq      = errors.New("transport: media sequence must be >= 1")
	errBadKey        = errors.New("transport: key must be 32 bytes")
	errAuth          = errors.New("transport: authentication failed")
)

// Packet is a decoded or to-be-encoded UDP datagram.
type Packet struct {
	Channel   byte
	Flags     byte
	SessionID [16]byte
	Seq       uint64
	Payload   []byte
}

// SessionIDFromString parses a UUID string, with or without hyphens, into its
// 16 raw bytes.
func SessionIDFromString(s string) ([16]byte, error) {
	var id [16]byte
	raw := s
	switch len(s) {
	case 36:
		if s[8] != '-' || s[13] != '-' || s[18] != '-' || s[23] != '-' {
			return id, errors.New("transport: invalid UUID hyphens")
		}
		raw = strings.NewReplacer("-", "").Replace(s)
	case 32:
	default:
		return id, errors.New("transport: invalid UUID length")
	}
	b, err := hex.DecodeString(raw)
	if err != nil || len(b) != 16 {
		return id, errors.New("transport: invalid UUID hex")
	}
	copy(id[:], b)
	return id, nil
}

func appendHeader(dst []byte, channel, flags byte, sessionID [16]byte, seq uint64, payloadLen int) []byte {
	dst = append(dst, Magic, Version, channel, flags)
	dst = append(dst, sessionID[:]...)
	var seqBuf [8]byte
	binary.BigEndian.PutUint64(seqBuf[:], seq)
	dst = append(dst, seqBuf[:]...)
	var lenBuf [2]byte
	binary.BigEndian.PutUint16(lenBuf[:], uint16(payloadLen))
	dst = append(dst, lenBuf[:]...)
	return dst
}

func validChannel(ch byte) bool {
	return ch <= ChannelFeedback
}

// HeaderOf parses and validates the outer header without any cryptography.
func HeaderOf(datagram []byte) (channel byte, sessionID [16]byte, err error) {
	if len(datagram) < HeaderSize {
		return 0, sessionID, errShortDatagram
	}
	if len(datagram) > MaxDatagramBytes {
		return 0, sessionID, errTooLarge
	}
	if datagram[0] != Magic {
		return 0, sessionID, errBadMagic
	}
	if datagram[1] != Version {
		return 0, sessionID, errBadVersion
	}
	channel = datagram[2]
	if !validChannel(channel) {
		return 0, sessionID, errBadChannel
	}
	copy(sessionID[:], datagram[4:20])
	if payloadLen := int(binary.BigEndian.Uint16(datagram[28:30])); payloadLen != len(datagram)-HeaderSize {
		return 0, sessionID, errBadLength
	}
	return channel, sessionID, nil
}

// EncodeHandshake builds an unencrypted channel-0 datagram containing the
// 49-byte handshake payload.
func EncodeHandshake(sessionID [16]byte, payload []byte) ([]byte, error) {
	if len(payload) != handshakePayloadSize {
		return nil, errBadLength
	}
	out := make([]byte, 0, HeaderSize+len(payload))
	out = appendHeader(out, ChannelHandshake, 0, sessionID, 0, len(payload))
	out = append(out, payload...)
	return out, nil
}

// EncodePacket encodes p into a datagram. Channel 0 is plaintext; channels 1-4
// are AES-256-GCM encrypted with key.
func EncodePacket(p Packet, key []byte) ([]byte, error) {
	if !validChannel(p.Channel) {
		return nil, errBadChannel
	}
	if p.Channel == ChannelHandshake {
		if p.Seq != 0 {
			return nil, errHandshakeSeq
		}
		return EncodeHandshake(p.SessionID, p.Payload)
	}
	if len(key) != KeySize {
		return nil, errBadKey
	}
	if p.Seq == 0 {
		return nil, errMediaSeq
	}
	if len(p.Payload) > maxPlaintext {
		return nil, errTooLarge
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	payloadLen := len(p.Payload) + gcmTagSize
	out := make([]byte, 0, HeaderSize+payloadLen)
	out = appendHeader(out, p.Channel, p.Flags, p.SessionID, p.Seq, payloadLen)
	nonce := makeNonce(p.Seq)
	sealed := gcm.Seal(out, nonce, p.Payload, out[:HeaderSize])
	return sealed, nil
}

// DecodePacket validates and decodes a datagram. Channel 0 is plaintext and
// validated for length and zero sequence; channels 1-4 require a 32-byte key.
func DecodePacket(datagram []byte, key []byte) (Packet, error) {
	channel, sessionID, err := HeaderOf(datagram)
	if err != nil {
		return Packet{}, err
	}
	var seq uint64
	seq = binary.BigEndian.Uint64(datagram[20:28])
	payload := datagram[HeaderSize:]

	if channel == ChannelHandshake {
		if seq != 0 {
			return Packet{}, errHandshakeSeq
		}
		if len(payload) != handshakePayloadSize {
			return Packet{}, errBadLength
		}
		return Packet{
			Channel:   channel,
			Flags:     datagram[3],
			SessionID: sessionID,
			Seq:       0,
			Payload:   append([]byte(nil), payload...),
		}, nil
	}

	if len(key) != KeySize {
		return Packet{}, errBadKey
	}
	if seq == 0 {
		return Packet{}, errMediaSeq
	}
	if len(payload) < gcmTagSize {
		return Packet{}, errBadLength
	}
	if len(payload)-gcmTagSize > maxPlaintext {
		return Packet{}, errBadLength
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return Packet{}, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return Packet{}, err
	}
	nonce := makeNonce(seq)
	plain, err := gcm.Open(nil, nonce, payload, datagram[:HeaderSize])
	if err != nil {
		return Packet{}, errAuth
	}
	return Packet{
		Channel:   channel,
		Flags:     datagram[3],
		SessionID: sessionID,
		Seq:       seq,
		Payload:   plain,
	}, nil
}

func makeNonce(seq uint64) []byte {
	var nonce [12]byte
	binary.BigEndian.PutUint64(nonce[4:], seq)
	return nonce[:]
}
