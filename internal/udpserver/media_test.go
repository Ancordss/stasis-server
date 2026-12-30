package udpserver

import (
	"bytes"
	"fmt"
	"testing"
	"time"

	"stasis.local/server/internal/capture"
	"stasis.local/server/internal/store"
	"stasis.local/server/internal/transport"
)

func waitPeerRatio(t *testing.T, srv *Server, sessionID string, want float64) {
	t.Helper()
	waitFor(t, fmt.Sprintf("fec ratio %v", want), func() bool {
		ratio, ok := serverPeerRatio(srv, sessionID)
		if !ok {
			return false
		}
		d := ratio - want
		if d < 0 {
			d = -d
		}
		return d < 1e-9
	})
}

func TestVideoDeliveryFECAndFeedback(t *testing.T) {
	fs := newFakeSessions()
	fx := fixtureFor(t, fs, testSessionID1, store.SessionStateActive)
	srv, addr := startTestServer(t, fs)

	// Without peer, non-keyframe media is discarded without effects.
	srv.HandleVideo(fx.id, capture.VideoFrame{PTSMicros: 1, Data: []byte("drop")})
	srv.HandleAudio(fx.id, capture.AudioFrame{PTSMicros: 1, Data: []byte("drop")})
	if serverHasPeer(srv, fx.id) {
		t.Fatal("peer registered without handshake")
	}

	c := newTestClient(t, addr, fx, testNonce(1))

	// Frame 1: keyframe multi-shard, without initial FEC.
	data1 := patternBytes(2500)
	srv.HandleVideo(fx.id, capture.VideoFrame{PTSMicros: 111, Keyframe: true, Data: data1})
	shards1 := readVideoShards(t, c, 3)
	for i, rs := range shards1 {
		sh := rs.shard
		if rs.pkt.SessionID != fx.raw {
			t.Fatalf("frame1 shard%d session mismatch", i)
		}
		if rs.pkt.Seq != uint64(i+1) {
			t.Fatalf("frame1 shard%d seq = %d, want %d", i, rs.pkt.Seq, i+1)
		}
		if sh.FrameID != 1 || sh.PTSMicros != 111 {
			t.Fatalf("frame1 shard%d id=%d pts=%d", i, sh.FrameID, sh.PTSMicros)
		}
		if !sh.Keyframe || sh.Config {
			t.Fatalf("frame1 shard%d flags key=%v config=%v", i, sh.Keyframe, sh.Config)
		}
		if sh.Parity || sh.GroupID != 0 || sh.GroupDataShards != 3 || sh.GroupParityShards != 0 || sh.ShardIndex != uint16(i) {
			t.Fatalf("frame1 shard%d meta = %+v", i, sh)
		}
		if sh.FrameSize != uint32(len(data1)) {
			t.Fatalf("frame1 shard%d frame size = %d, want %d", i, sh.FrameSize, len(data1))
		}
	}
	if got := reconstructFrame(t, shards1, len(data1)); !bytes.Equal(got, data1) {
		t.Fatal("frame1 reconstruction mismatch")
	}

	// Frame 2: monotonic frame id and seq, config flag.
	data2 := patternBytes(1200)
	srv.HandleVideo(fx.id, capture.VideoFrame{PTSMicros: 222, Config: true, Data: data2})
	shards2 := readVideoShards(t, c, 2)
	for i, rs := range shards2 {
		sh := rs.shard
		if rs.pkt.Seq != uint64(4+i) {
			t.Fatalf("frame2 shard%d seq = %d, want %d", i, rs.pkt.Seq, 4+i)
		}
		if sh.FrameID != 2 || sh.PTSMicros != 222 || sh.Keyframe || !sh.Config {
			t.Fatalf("frame2 shard%d = %+v", i, sh)
		}
		if sh.GroupDataShards != 2 || sh.GroupParityShards != 0 {
			t.Fatalf("frame2 shard%d FEC = %d/%d, want 2/0", i, sh.GroupDataShards, sh.GroupParityShards)
		}
		if sh.FrameSize != uint32(len(data2)) {
			t.Fatalf("frame2 shard%d frame size = %d", i, sh.FrameSize)
		}
	}
	if got := reconstructFrame(t, shards2, len(data2)); !bytes.Equal(got, data2) {
		t.Fatal("frame2 reconstruction mismatch")
	}

	// STATS with loss raises fec_ratio to 0.20; the next frame carries parity.
	c.sendFeedback(transport.Feedback{Type: transport.FeedbackStats, LossPermille: 100, RTTUS: 1000, FPSX100: 6000})
	waitPeerRatio(t, srv, fx.id, 0.20)

	data3 := patternBytes(3000)
	srv.HandleVideo(fx.id, capture.VideoFrame{PTSMicros: 333, Data: data3})
	shards3 := readVideoShards(t, c, 4)
	if len(shards3) != 4 {
		t.Fatalf("frame3 shard count = %d, want 4", len(shards3))
	}
	for i, rs := range shards3 {
		if rs.pkt.Seq != uint64(6+i) {
			t.Fatalf("frame3 shard%d seq = %d, want %d", i, rs.pkt.Seq, 6+i)
		}
		if rs.shard.FrameID != 3 || rs.shard.FrameSize != uint32(len(data3)) {
			t.Fatalf("frame3 shard%d meta = %+v", i, rs.shard)
		}
		if rs.shard.GroupDataShards != 3 || rs.shard.GroupParityShards != 1 {
			t.Fatalf("frame3 shard%d FEC = %d/%d, want 3/1", i, rs.shard.GroupDataShards, rs.shard.GroupParityShards)
		}
		isParity := rs.shard.ShardIndex == 3
		if rs.shard.Parity != isParity {
			t.Fatalf("frame3 shard%d parity=%v index=%d", i, rs.shard.Parity, rs.shard.ShardIndex)
		}
	}

	// Recover the frame by losing one data shard using parity.
	available := make(map[int][]byte)
	for _, rs := range shards3 {
		if rs.shard.ShardIndex == 1 {
			continue
		}
		available[int(rs.shard.ShardIndex)] = rs.shard.Data
	}
	recovered, err := transport.RSDecode(available, 3, 1, transport.VideoShardSize)
	if err != nil {
		t.Fatalf("RSDecode: %v", err)
	}
	recon := make([]byte, 0, 3*transport.VideoShardSize)
	for _, d := range recovered {
		recon = append(recon, d...)
	}
	if !bytes.Equal(recon[:len(data3)], data3) {
		t.Fatal("FEC recovery mismatch")
	}

	// NACK for unknown frame is ignored; valid NACK retransmits the cached
	// shard with a new outer seq and the same inner payload.
	originalShard := shards3[1]
	c.sendFeedback(transport.Feedback{
		Type:    transport.FeedbackNACK,
		FrameID: 9999,
		Nacks:   []transport.NackEntry{{GroupID: 0, ShardIndex: 0}},
	})
	c.sendFeedback(transport.Feedback{
		Type:    transport.FeedbackNACK,
		FrameID: 3,
		Nacks:   []transport.NackEntry{{GroupID: 0, ShardIndex: 1}},
	})
	retrans := readPacket(t, c.conn, c.keys.S2CVideo, 3*time.Second)
	if retrans.Channel != transport.ChannelVideo {
		t.Fatalf("retransmit channel = %d", retrans.Channel)
	}
	if retrans.Seq != 10 {
		t.Fatalf("retransmit seq = %d, want 10", retrans.Seq)
	}
	if !bytes.Equal(retrans.Payload, originalShard.pkt.Payload) {
		t.Fatal("retransmitted shard payload differs from cached shard")
	}
	retransShard, err := transport.DecodeVideoShard(retrans.Payload)
	if err != nil {
		t.Fatalf("DecodeVideoShard retransmit: %v", err)
	}
	if retransShard.FrameID != originalShard.shard.FrameID || retransShard.ShardIndex != originalShard.shard.ShardIndex ||
		!bytes.Equal(retransShard.Data, originalShard.shard.Data) {
		t.Fatal("retransmitted shard content mismatch")
	}
	expectNoPacket(t, c.conn, 120*time.Millisecond)

	// PLI resends the last keyframe with a NEW frameID (the client assembler
	// discards old frameIDs). With FEC 0.20 there are 3 data + 1 parity.
	c.sendFeedback(transport.Feedback{Type: transport.FeedbackPLI, FrameID: 0})
	pliShards := readVideoShards(t, c, 4)
	for i, rs := range pliShards {
		if rs.pkt.Seq != uint64(11+i) {
			t.Fatalf("PLI shard%d seq = %d, want %d", i, rs.pkt.Seq, 11+i)
		}
		if rs.shard.FrameID != 4 || !rs.shard.Keyframe || rs.shard.PTSMicros != 111 {
			t.Fatalf("PLI shard%d mismatch: %+v", i, rs.shard)
		}
	}
	if got := reconstructFrame(t, pliShards, len(data1)); !bytes.Equal(got, data1) {
		t.Fatal("PLI keyframe reconstruction mismatch")
	}

	// Even if the peer frame cache (30 frames) evicted the keyframe, PLI must
	// resend it from cachedVideoKeyframe with an even newer frameID.
	for i := range 35 {
		srv.HandleVideo(fx.id, capture.VideoFrame{
			PTSMicros: int64(1000 + i),
			Data:      []byte{byte(i), 1, 2},
		})
		_ = readVideoShards(t, c, 2) // 1 data + 1 parity with ratio 0.20.
	}
	c.sendFeedback(transport.Feedback{Type: transport.FeedbackPLI, FrameID: 0})
	pliAfterEviction := readVideoShards(t, c, 4)
	for _, rs := range pliAfterEviction {
		if rs.shard.FrameID != 40 || !rs.shard.Keyframe || rs.shard.PTSMicros != 111 {
			t.Fatalf("evicted-keyframe PLI shard mismatch: %+v", rs.shard)
		}
	}
	if got := reconstructFrame(t, pliAfterEviction, len(data1)); !bytes.Equal(got, data1) {
		t.Fatal("evicted-keyframe PLI reconstruction mismatch")
	}

	// STATS without loss decrements 0.02; low/high loss clamps [0.05, 0.30].
	c.sendFeedback(transport.Feedback{Type: transport.FeedbackStats, LossPermille: 0})
	waitPeerRatio(t, srv, fx.id, 0.18)
	c.sendFeedback(transport.Feedback{Type: transport.FeedbackStats, LossPermille: 1})
	waitPeerRatio(t, srv, fx.id, 0.05)
	c.sendFeedback(transport.Feedback{Type: transport.FeedbackStats, LossPermille: 500})
	waitPeerRatio(t, srv, fx.id, 0.30)

	// BITRATE_REQUEST, INPUT_ACK and KEEPALIVE are ignored but count as activity.
	notesBefore := fs.NoteCount(fx.id)
	c.sendFeedback(transport.Feedback{Type: transport.FeedbackKeepalive})
	c.sendFeedback(transport.Feedback{Type: transport.FeedbackBitrateRequest, BitrateKbps: 4000})
	c.sendFeedback(transport.Feedback{Type: transport.FeedbackInputAck, InputID: 77})
	waitFor(t, "activity from ignored feedback", func() bool {
		return fs.NoteCount(fx.id) == notesBefore+3
	})

	// Feedback with unknown type (raw payload) is ignored.
	c.sendRawFeedbackPayload([]byte{200})
	expectNoPacket(t, c.conn, 150*time.Millisecond)
}

func TestAudioDelivery(t *testing.T) {
	fs := newFakeSessions()
	fx := fixtureFor(t, fs, testSessionID1, store.SessionStateActive)
	srv, addr := startTestServer(t, fs)

	srv.HandleAudio(fx.id, capture.AudioFrame{PTSMicros: 1, Data: []byte("drop")})
	c := newTestClient(t, addr, fx, testNonce(1))

	audio1 := patternBytes(100)
	srv.HandleAudio(fx.id, capture.AudioFrame{PTSMicros: 9001, Config: true, Data: audio1})
	pkt := readPacket(t, c.conn, c.keys.S2CAudio, 3*time.Second)
	if pkt.Channel != transport.ChannelAudio || pkt.Seq != 1 || pkt.SessionID != fx.raw {
		t.Fatalf("audio1 header channel=%d seq=%d sid=%x", pkt.Channel, pkt.Seq, pkt.SessionID)
	}
	pts, config, data, err := transport.DecodeAudioPayload(pkt.Payload)
	if err != nil {
		t.Fatalf("DecodeAudioPayload audio1: %v", err)
	}
	if pts != 9001 || !config || !bytes.Equal(data, audio1) {
		t.Fatalf("audio1 decoded pts=%d config=%v data match=%v", pts, config, bytes.Equal(data, audio1))
	}

	// Max AAC (1142 bytes) occupies exactly 1200 bytes on the wire.
	audio2 := patternBytes(1142)
	srv.HandleAudio(fx.id, capture.AudioFrame{PTSMicros: 9002, Data: audio2})
	pkt = readPacket(t, c.conn, c.keys.S2CAudio, 3*time.Second)
	if pkt.Seq != 2 {
		t.Fatalf("audio2 seq = %d, want 2", pkt.Seq)
	}
	pts, config, data, err = transport.DecodeAudioPayload(pkt.Payload)
	if err != nil {
		t.Fatalf("DecodeAudioPayload audio2: %v", err)
	}
	if pts != 9002 || config || !bytes.Equal(data, audio2) {
		t.Fatalf("audio2 decoded pts=%d config=%v match=%v", pts, config, bytes.Equal(data, audio2))
	}

	// Empty or too-large data are discarded without consuming seq.
	srv.HandleAudio(fx.id, capture.AudioFrame{PTSMicros: 9003, Data: nil})
	srv.HandleAudio(fx.id, capture.AudioFrame{PTSMicros: 9003, Data: patternBytes(1143)})

	audio3 := []byte{1, 2, 3, 4}
	srv.HandleAudio(fx.id, capture.AudioFrame{PTSMicros: 9004, Data: audio3})
	pkt = readPacket(t, c.conn, c.keys.S2CAudio, 3*time.Second)
	if pkt.Seq != 3 {
		t.Fatalf("audio3 seq = %d, want 3", pkt.Seq)
	}
	pts, config, data, err = transport.DecodeAudioPayload(pkt.Payload)
	if err != nil {
		t.Fatalf("DecodeAudioPayload audio3: %v", err)
	}
	if pts != 9004 || config || !bytes.Equal(data, audio3) {
		t.Fatalf("audio3 decoded pts=%d config=%v match=%v", pts, config, bytes.Equal(data, audio3))
	}
}
