package udpserver

import (
	"crypto/rand"
	"encoding/base64"
	"log/slog"
	"net"

	"stasis.local/server/internal/store"
	"stasis.local/server/internal/transport"
)

const sessionSecretSize = 32

func (s *Server) handleHandshake(dgram []byte, sessionRaw [16]byte, addr net.Addr, conn net.PacketConn) {
	pkt, err := transport.DecodePacket(dgram, nil)
	if err != nil || pkt.Channel != transport.ChannelHandshake {
		return
	}

	sessionID := formatSessionID(sessionRaw)

	ctx, cancel := s.callContext()
	defer cancel()

	sess, err := s.sessions.GetSession(ctx, sessionID)
	if err != nil {
		return
	}
	if sess.State != store.SessionStateActive && sess.State != store.SessionStateSuspended {
		return
	}

	secret, err := base64.RawURLEncoding.DecodeString(sess.Secret)
	if err != nil || len(secret) != sessionSecretSize {
		return
	}

	clientNonce, err := transport.VerifyHelloPayload(sessionRaw, secret, pkt.Payload)
	if err != nil {
		return
	}

	if err := s.sessions.NoteActivity(ctx, sessionID); err != nil {
		return
	}

	var serverNonce [16]byte
	if _, err := rand.Read(serverNonce[:]); err != nil {
		slog.Warn("udpserver: generate server nonce failed", "err", err)
		return
	}

	acceptPayload, err := transport.NewAcceptPayload(sessionRaw, secret, clientNonce, serverNonce)
	if err != nil {
		return
	}
	acceptDgram, err := transport.EncodeHandshake(sessionRaw, acceptPayload)
	if err != nil {
		return
	}
	if _, err := conn.WriteTo(acceptDgram, addr); err != nil {
		slog.Debug("udpserver: write accept failed", "err", err, "session", sessionID)
		return
	}

	keys, err := transport.DeriveKeys(secret, clientNonce, serverNonce)
	if err != nil {
		slog.Warn("udpserver: derive keys failed", "err", err, "session", sessionID)
		return
	}

	s.registerPeer(sessionID, sessionRaw, addr, keys)
}
