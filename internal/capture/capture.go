// Package capture implements a minimal scrcpy v5.2 client protocol for a
// virtual display session over ADB reverse TCP sockets.
package capture

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// ServerVersion is the scrcpy server protocol version used by this package.
const ServerVersion = "5.2"

const (
	remoteJarPath = "/data/local/tmp/scrcpy-server.jar"

	videoCodecH264 uint32 = 0x68323634 // "h264"
	videoCodecHEVC uint32 = 0x68323635 // "h265"
	audioCodecAAC  uint32 = 0x00616163 // "\x00aac"

	frameHeaderSize = 12
	channelSize     = 32
	maxFrameSize    = 16 * 1024 * 1024

	sessionFlag  byte   = 0x80
	configFlag   byte   = 0x40
	keyframeFlag byte   = 0x20
	ptsMask      uint64 = (1 << 61) - 1

	setupTimeout  = 30 * time.Second
	writeTimeout  = 5 * time.Second
	reverseBGTime = 2 * time.Second

	controlTypeKey      byte = 0
	controlTypeText     byte = 1
	controlTypeTouch    byte = 2
	controlTypeScroll   byte = 3
	controlTypeStartApp byte = 16
	maxPackageLength         = 255
	maxTextBytes             = 300
	scrollFixedPointMax      = 32767
	pressureFixedMax         = 65535
)

// Spec describes the virtual display session to start.
type Spec struct {
	Package          string
	Width            int
	Height           int
	DPI              int
	FPS              int
	VideoCodec       string // "h264" or "hevc"
	VideoBitrateKbps int
	AudioCodec       string // "aac"
}

// VideoFrame is a single encoded video frame from the server stream.
type VideoFrame struct {
	PTSMicros int64
	Keyframe  bool
	Config    bool
	Data      []byte
}

// AudioFrame is a single encoded audio frame from the server stream.
type AudioFrame struct {
	PTSMicros int64
	Config    bool
	Data      []byte
}

// TouchAction identifies the kind of touch injection.
type TouchAction int

const (
	TouchDown TouchAction = iota
	TouchUp
	TouchMove
	TouchCancel
)

// Process represents the scrcpy server process started on the device.
type Process interface {
	Wait() error
	Kill() error
}

// ADB is the subset of ADB operations needed to start and stop a session.
type ADB interface {
	Push(ctx context.Context, host, localPath, remotePath string) error
	Reverse(ctx context.Context, host, socketName string, port int) error
	RemoveReverse(ctx context.Context, host, socketName string) error
	StartShell(ctx context.Context, host string, args ...string) (Process, error)
}

// Session is a running virtual display session.
type Session struct {
	ctx    context.Context
	cancel context.CancelFunc

	adb         ADB
	host        string
	socketName  string
	proc        Process
	ln          net.Listener
	videoConn   net.Conn
	audioConn   net.Conn
	controlConn net.Conn

	videoCh chan VideoFrame
	audioCh chan AudioFrame
	done    chan struct{}

	wg          sync.WaitGroup
	cleanupOnce sync.Once
	writeMu     sync.Mutex
	errMu       sync.Mutex
	firstErr    error
	dimMu       sync.RWMutex
	width       int
	height      int
}

// Start validates the spec, starts the scrcpy server on the device through
// ADB, accepts the video/audio/control connections, and returns a Session.
func Start(ctx context.Context, spec Spec, host string, adb ADB, jarPath string) (*Session, error) {
	if err := validateSpec(spec); err != nil {
		return nil, err
	}
	if adb == nil {
		return nil, errors.New("capture: adb is nil")
	}
	if err := checkJarReadable(jarPath); err != nil {
		return nil, err
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("capture: listen: %w", err)
	}

	port, err := listenerPort(ln)
	if err != nil {
		_ = ln.Close()
		return nil, err
	}

	sid, err := randomSCID()
	if err != nil {
		_ = ln.Close()
		return nil, fmt.Errorf("capture: random scid: %w", err)
	}
	socketName := "scrcpy_" + sid

	var proc Process
	var conns []net.Conn
	setupCtx, cancelSetup := context.WithTimeout(ctx, setupTimeout)
	defer cancelSetup()

	cleanupSetup := func() {
		for _, c := range conns {
			if c != nil {
				_ = c.Close()
			}
		}
		_ = ln.Close()
		killAndReap(proc)
		removeReverse(adb, host, socketName)
	}

	if err := adb.Reverse(ctx, host, socketName, port); err != nil {
		cleanupSetup()
		return nil, fmt.Errorf("capture: adb reverse: %w", err)
	}
	if err := adb.Push(ctx, host, jarPath, remoteJarPath); err != nil {
		cleanupSetup()
		return nil, fmt.Errorf("capture: adb push: %w", err)
	}

	args := buildServerArgs(spec, sid)
	p, err := adb.StartShell(ctx, host, args...)
	if err != nil {
		killAndReap(p)
		cleanupSetup()
		return nil, fmt.Errorf("capture: adb start shell: %w", err)
	}
	proc = p

	for i := range 3 {
		c, err := acceptConn(setupCtx, ln)
		if err != nil {
			cleanupSetup()
			return nil, fmt.Errorf("capture: accept connection %d: %w", i, err)
		}
		conns = append(conns, c)
	}
	_ = ln.Close()

	videoID, err := readCodecID(setupCtx, conns[0])
	if err != nil {
		cleanupSetup()
		return nil, fmt.Errorf("capture: read video codec id: %w", err)
	}
	if want := expectedVideoCodecID(spec.VideoCodec); videoID != want {
		cleanupSetup()
		return nil, fmt.Errorf("capture: video codec mismatch: got %#08x, want %#08x", videoID, want)
	}

	audioID, err := readCodecID(setupCtx, conns[1])
	if err != nil {
		cleanupSetup()
		return nil, fmt.Errorf("capture: read audio codec id: %w", err)
	}
	if audioID != audioCodecAAC {
		cleanupSetup()
		return nil, fmt.Errorf("capture: audio codec mismatch: got %#08x, want %#08x", audioID, audioCodecAAC)
	}

	sctx, scancel := context.WithCancel(ctx)
	s := &Session{
		ctx:         sctx,
		cancel:      scancel,
		adb:         adb,
		host:        host,
		socketName:  socketName,
		proc:        proc,
		ln:          ln,
		videoConn:   conns[0],
		audioConn:   conns[1],
		controlConn: conns[2],
		videoCh:     make(chan VideoFrame, channelSize),
		audioCh:     make(chan AudioFrame, channelSize),
		done:        make(chan struct{}),
		width:       spec.Width,
		height:      spec.Height,
	}

	s.wg.Add(3)
	go s.cleanupAndSignal()
	go s.videoLoop()
	go s.audioLoop()
	go s.controlLoop()

	if err := s.writeStartApp(spec.Package); err != nil {
		s.cancel()
		<-s.done
		return nil, fmt.Errorf("capture: send start app: %w", err)
	}

	return s, nil
}

// Video returns the channel of video frames produced by the server.
func (s *Session) Video() <-chan VideoFrame {
	return s.videoCh
}

// Audio returns the channel of audio frames produced by the server.
func (s *Session) Audio() <-chan AudioFrame {
	return s.audioCh
}

// Err returns the first session error observed by the stream readers.
func (s *Session) Err() error {
	s.errMu.Lock()
	defer s.errMu.Unlock()
	return s.firstErr
}

// Done returns a channel that is closed once the session has stopped and all
// goroutines and cleanup have finished.
func (s *Session) Done() <-chan struct{} {
	return s.done
}

// Close stops the session, tears down connections and process, and waits for
// completion. It is safe to call multiple times.
func (s *Session) Close() error {
	s.cancel()
	<-s.done
	return nil
}

// SendTouch serializes and sends an inject-touch control message.
func (s *Session) SendTouch(ctx context.Context, action TouchAction, pointerID uint64, xNorm, yNorm, pressure float64) error {
	if action < TouchDown || action > TouchCancel {
		return fmt.Errorf("capture: invalid touch action %d", action)
	}
	w, h := s.dimensions()
	var buf [32]byte
	buf[0] = controlTypeTouch
	buf[1] = byte(action)
	binary.BigEndian.PutUint64(buf[2:10], pointerID)
	binary.BigEndian.PutUint32(buf[10:14], mapCoord(xNorm, w))
	binary.BigEndian.PutUint32(buf[14:18], mapCoord(yNorm, h))
	binary.BigEndian.PutUint16(buf[18:20], dimU16(w))
	binary.BigEndian.PutUint16(buf[20:22], dimU16(h))
	binary.BigEndian.PutUint16(buf[22:24], pressureU16(pressure))
	// buf[24:28] action_button = 0, buf[28:32] buttons = 0.
	return s.writeControl(ctx, buf[:])
}

// SendKey serializes and sends an inject-keycode control message.
func (s *Session) SendKey(ctx context.Context, keycode int32, down bool, repeat uint16) error {
	if keycode < 0 {
		return fmt.Errorf("capture: invalid keycode %d", keycode)
	}
	var buf [14]byte
	buf[0] = controlTypeKey
	if down {
		buf[1] = 0
	} else {
		buf[1] = 1
	}
	binary.BigEndian.PutUint32(buf[2:6], uint32(keycode))
	binary.BigEndian.PutUint32(buf[6:10], uint32(repeat))
	// buf[10:14] metastate = 0.
	return s.writeControl(ctx, buf[:])
}

// SendText serializes and sends an inject-text control message.
func (s *Session) SendText(ctx context.Context, text string) error {
	if text == "" {
		return nil
	}
	truncated := truncateUTF8(text, maxTextBytes)
	if truncated == "" {
		return nil
	}
	b := []byte(truncated)
	buf := make([]byte, 5+len(b))
	buf[0] = controlTypeText
	binary.BigEndian.PutUint32(buf[1:5], uint32(len(b)))
	copy(buf[5:], b)
	return s.writeControl(ctx, buf)
}

// SendScroll serializes and sends a scroll control message.
func (s *Session) SendScroll(ctx context.Context, xNorm, yNorm, dxNorm, dyNorm float64) error {
	w, h := s.dimensions()
	var buf [21]byte
	buf[0] = controlTypeScroll
	binary.BigEndian.PutUint32(buf[1:5], mapCoord(xNorm, w))
	binary.BigEndian.PutUint32(buf[5:9], mapCoord(yNorm, h))
	binary.BigEndian.PutUint16(buf[9:11], dimU16(w))
	binary.BigEndian.PutUint16(buf[11:13], dimU16(h))
	binary.BigEndian.PutUint16(buf[13:15], uint16(scrollFixed(dxNorm)))
	binary.BigEndian.PutUint16(buf[15:17], uint16(scrollFixed(dyNorm)))
	// buf[17:21] buttons = 0.
	return s.writeControl(ctx, buf[:])
}

func (s *Session) writeStartApp(pkg string) error {
	b := []byte(pkg)
	if len(b) > maxPackageLength {
		return fmt.Errorf("capture: package too long: %d bytes", len(b))
	}
	msg := make([]byte, 2+len(b))
	msg[0] = controlTypeStartApp
	msg[1] = byte(len(b))
	copy(msg[2:], b)
	return s.writeControl(s.ctx, msg)
}

func (s *Session) writeControl(ctx context.Context, payload []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.ctx.Err(); err != nil {
		return err
	}
	if s.controlConn == nil {
		return errors.New("capture: control connection closed")
	}
	if err := s.controlConn.SetWriteDeadline(time.Now().Add(writeTimeout)); err != nil {
		return fmt.Errorf("capture: set control write deadline: %w", err)
	}
	if _, err := s.controlConn.Write(payload); err != nil {
		return fmt.Errorf("capture: write control: %w", err)
	}
	return nil
}

func (s *Session) videoLoop() {
	defer s.wg.Done()
	defer close(s.videoCh)

	hdr := make([]byte, frameHeaderSize)
	for {
		if _, err := io.ReadFull(s.videoConn, hdr); err != nil {
			s.fail(fmt.Errorf("capture: read video header: %w", err))
			return
		}
		if hdr[0]&sessionFlag != 0 {
			w := binary.BigEndian.Uint32(hdr[4:8])
			h := binary.BigEndian.Uint32(hdr[8:12])
			s.setDimensions(int(w), int(h))
			continue
		}
		size := binary.BigEndian.Uint32(hdr[8:12])
		if size == 0 || size > maxFrameSize {
			s.fail(fmt.Errorf("capture: invalid video frame size %d", size))
			return
		}
		data := make([]byte, int(size))
		if _, err := io.ReadFull(s.videoConn, data); err != nil {
			s.fail(fmt.Errorf("capture: read video payload: %w", err))
			return
		}
		frame := VideoFrame{
			PTSMicros: int64(binary.BigEndian.Uint64(hdr[0:8]) & ptsMask),
			Keyframe:  hdr[0]&keyframeFlag != 0,
			Config:    hdr[0]&configFlag != 0,
			Data:      data,
		}
		select {
		case s.videoCh <- frame:
		case <-s.ctx.Done():
			return
		}
	}
}

func (s *Session) audioLoop() {
	defer s.wg.Done()
	defer close(s.audioCh)

	hdr := make([]byte, frameHeaderSize)
	for {
		if _, err := io.ReadFull(s.audioConn, hdr); err != nil {
			s.fail(fmt.Errorf("capture: read audio header: %w", err))
			return
		}
		size := binary.BigEndian.Uint32(hdr[8:12])
		if size == 0 || size > maxFrameSize {
			s.fail(fmt.Errorf("capture: invalid audio frame size %d", size))
			return
		}
		data := make([]byte, int(size))
		if _, err := io.ReadFull(s.audioConn, data); err != nil {
			s.fail(fmt.Errorf("capture: read audio payload: %w", err))
			return
		}
		frame := AudioFrame{
			PTSMicros: int64(binary.BigEndian.Uint64(hdr[0:8]) & ptsMask),
			Config:    hdr[0]&configFlag != 0,
			Data:      data,
		}
		select {
		case s.audioCh <- frame:
		case <-s.ctx.Done():
			return
		}
	}
}

func (s *Session) controlLoop() {
	defer s.wg.Done()
	buf := make([]byte, 4096)
	for {
		if _, err := s.controlConn.Read(buf); err != nil {
			s.fail(fmt.Errorf("capture: read control: %w", err))
			return
		}
	}
}

func killAndReap(proc Process) {
	if proc == nil {
		return
	}
	_ = proc.Kill()
	go func() { _ = proc.Wait() }()
}

func (s *Session) fail(err error) {
	if err == nil {
		return
	}
	s.errMu.Lock()
	if s.firstErr == nil && s.ctx.Err() == nil {
		s.firstErr = err
	}
	s.errMu.Unlock()
	s.cancel()
}

func (s *Session) cleanupAndSignal() {
	<-s.ctx.Done()
	s.cleanup()
	s.wg.Wait()
	close(s.done)
}

func (s *Session) cleanup() {
	s.cleanupOnce.Do(func() {
		s.cancel()
		if s.ln != nil {
			_ = s.ln.Close()
		}
		for _, c := range []net.Conn{s.videoConn, s.audioConn, s.controlConn} {
			if c != nil {
				_ = c.Close()
			}
		}
		killAndReap(s.proc)
		removeReverse(s.adb, s.host, s.socketName)
	})
}

func (s *Session) setDimensions(w, h int) {
	s.dimMu.Lock()
	s.width = w
	s.height = h
	s.dimMu.Unlock()
}

func (s *Session) dimensions() (int, int) {
	s.dimMu.RLock()
	defer s.dimMu.RUnlock()
	return s.width, s.height
}

func removeReverse(adb ADB, host, socketName string) {
	if adb == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), reverseBGTime)
	_ = adb.RemoveReverse(ctx, host, socketName)
	cancel()
}

func validateSpec(spec Spec) error {
	if spec.Package == "" {
		return errors.New("capture: package is required")
	}
	if len(spec.Package) > maxPackageLength {
		return fmt.Errorf("capture: package exceeds %d bytes", maxPackageLength)
	}
	if !utf8.ValidString(spec.Package) {
		return errors.New("capture: package is not valid UTF-8")
	}
	if spec.Width <= 0 || spec.Height <= 0 || spec.DPI <= 0 || spec.FPS <= 0 {
		return errors.New("capture: width, height, dpi and fps must be positive")
	}
	if spec.VideoCodec != "h264" && spec.VideoCodec != "hevc" {
		return fmt.Errorf("capture: unsupported video codec %q", spec.VideoCodec)
	}
	if spec.VideoBitrateKbps <= 0 {
		return errors.New("capture: video bitrate must be positive")
	}
	if spec.AudioCodec != "aac" {
		return fmt.Errorf("capture: unsupported audio codec %q", spec.AudioCodec)
	}
	return nil
}

func checkJarReadable(path string) error {
	if path == "" {
		return errors.New("capture: jar path is required")
	}
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("capture: open jar: %w", err)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return fmt.Errorf("capture: stat jar: %w", err)
	}
	if st.IsDir() {
		return fmt.Errorf("capture: jar path is a directory: %s", path)
	}
	return nil
}

func buildServerArgs(spec Spec, scid string) []string {
	return []string{
		"CLASSPATH=" + remoteJarPath,
		"app_process",
		"/",
		"com.genymobile.scrcpy.Server",
		ServerVersion,
		"scid=" + scid,
		"log_level=info",
		"video=true",
		"audio=true",
		"control=true",
		"video_codec=" + spec.VideoCodec,
		"audio_codec=aac",
		"audio_bit_rate=192000",
		fmt.Sprintf("max_fps=%d", spec.FPS),
		fmt.Sprintf("video_bit_rate=%d", spec.VideoBitrateKbps*1000),
		fmt.Sprintf("new_display=%dx%d/%d", spec.Width, spec.Height, spec.DPI),
		"vd_system_decorations=false",
		"display_ime_policy=hide",
		"send_device_meta=false",
		"tunnel_forward=false",
		"cleanup=true",
	}
}

func expectedVideoCodecID(codec string) uint32 {
	if codec == "hevc" {
		return videoCodecHEVC
	}
	return videoCodecH264
}

func randomSCID() (string, error) {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	scid := binary.BigEndian.Uint32(b[:]) & 0x7fffffff
	return fmt.Sprintf("%08x", scid), nil
}

func listenerPort(ln net.Listener) (int, error) {
	if tcp, ok := ln.Addr().(*net.TCPAddr); ok {
		return tcp.Port, nil
	}
	return 0, fmt.Errorf("capture: unexpected listener address %s", ln.Addr())
}

func acceptConn(ctx context.Context, ln net.Listener) (net.Conn, error) {
	type result struct {
		conn net.Conn
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		c, err := ln.Accept()
		ch <- result{conn: c, err: err}
	}()

	select {
	case r := <-ch:
		if r.err != nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			return nil, r.err
		}
		if err := ctx.Err(); err != nil {
			_ = r.conn.Close()
			return nil, err
		}
		return r.conn, nil
	case <-ctx.Done():
		_ = ln.Close()
		r := <-ch
		if r.conn != nil {
			_ = r.conn.Close()
		}
		return nil, ctx.Err()
	}
}

func readCodecID(ctx context.Context, conn net.Conn) (uint32, error) {
	type result struct {
		id  uint32
		err error
	}
	ch := make(chan result, 1)
	go func() {
		var b [4]byte
		if _, err := io.ReadFull(conn, b[:]); err != nil {
			ch <- result{err: err}
			return
		}
		ch <- result{id: binary.BigEndian.Uint32(b[:])}
	}()

	select {
	case r := <-ch:
		if r.err != nil {
			if err := ctx.Err(); err != nil {
				return 0, err
			}
			return 0, r.err
		}
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		return r.id, nil
	case <-ctx.Done():
		_ = conn.Close()
		<-ch
		return 0, ctx.Err()
	}
}

func clampFloat(v, lo, hi float64) float64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func mapCoord(norm float64, size int) uint32 {
	if size <= 1 {
		return 0
	}
	return uint32(math.Round(clampFloat(norm, 0, 1) * float64(size-1)))
}

func dimU16(n int) uint16 {
	if n < 0 {
		return 0
	}
	if n > math.MaxUint16 {
		return math.MaxUint16
	}
	return uint16(n)
}

func pressureU16(p float64) uint16 {
	return uint16(math.Round(clampFloat(p, 0, 1) * pressureFixedMax))
}

func scrollFixed(v float64) int16 {
	return int16(math.Round(clampFloat(v, -1, 1) * scrollFixedPointMax))
}

func truncateUTF8(text string, maxBytes int) string {
	if !utf8.ValidString(text) {
		text = strings.ToValidUTF8(text, "\uFFFD")
	}
	if len(text) <= maxBytes {
		return text
	}
	b := []byte(text)[:maxBytes]
	for len(b) > 0 && !utf8.Valid(b) {
		b = b[:len(b)-1]
	}
	return string(b)
}
