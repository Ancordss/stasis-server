package transport

import (
	"bytes"
	"encoding/binary"
	"reflect"
	"strings"
	"testing"
)

func TestInputRoundTripAllTypes(t *testing.T) {
	inputs := []Input{
		{InputID: 1, Type: InputTouchDown, PointerID: 0, XNorm: 32768, YNorm: 16384, Pressure: 65535},
		{InputID: 2, Type: InputTouchMove, PointerID: 9, Flags: 0x03, XNorm: 0, YNorm: 65535, Pressure: 100},
		{InputID: 3, Type: InputTouchUp, PointerID: 1, XNorm: 123, YNorm: 456, Pressure: 0},
		{InputID: 4, Type: InputTouchCancel, PointerID: 9, XNorm: 65535, YNorm: 0, Pressure: 7},
		{InputID: 5, Type: InputKey, PointerID: 0xFF, Keycode: 3, KeyDown: true, Repeat: 0},
		{InputID: 6, Type: InputKey, PointerID: 0xFF, Flags: 0x01, Keycode: 66, KeyDown: false, Repeat: 2},
		{InputID: 7, Type: InputText, PointerID: 0xFF, Text: "hola ✓"},
		{InputID: 8, Type: InputClipboard, PointerID: 0xFF, Text: "portapapeles"},
		{InputID: 9, Type: InputScroll, PointerID: 0xFF, Flags: 1, XNorm: 1000, YNorm: 2000, ScrollDX: -100, ScrollDY: 200},
		{InputID: 0xFFFFFFFF, Type: InputText, PointerID: 0xFF, Text: strings.Repeat("a", 256)},
	}
	for i, in := range inputs {
		raw, err := EncodeInput(in)
		if err != nil {
			t.Fatalf("case %d: EncodeInput: %v", i, err)
		}
		got, err := DecodeInput(raw)
		if err != nil {
			t.Fatalf("case %d: DecodeInput: %v", i, err)
		}
		if !reflect.DeepEqual(got, in) {
			t.Fatalf("case %d roundtrip mismatch:\n got %+v\nwant %+v", i, got, in)
		}
	}
}

func TestInputGoldenBytes(t *testing.T) {
	cases := []struct {
		name string
		in   Input
		want []byte
	}{
		{
			name: "touch_down",
			in:   Input{InputID: 1, Type: InputTouchDown, PointerID: 0, XNorm: 32768, YNorm: 16384, Pressure: 65535},
			want: []byte{
				0x00, 0x00, 0x00, 0x01, // input_id 1
				0x01,       // type TOUCH_DOWN
				0x00,       // pointer_id 0
				0x00,       // flags
				0x00,       // reserved
				0x80, 0x00, // x_norm 32768
				0x40, 0x00, // y_norm 16384
				0xff, 0xff, // pressure 65535
			},
		},
		{
			name: "key_down",
			in:   Input{InputID: 2, Type: InputKey, PointerID: 0xFF, Keycode: 4, KeyDown: true, Repeat: 1},
			want: []byte{
				0x00, 0x00, 0x00, 0x02, // input_id 2
				0x05,                   // type KEY
				0xff,                   // pointer_id 0xFF
				0x00,                   // flags
				0x00,                   // reserved
				0x00, 0x00, 0x00, 0x04, // keycode 4
				0x00,       // action 0 (down)
				0x00, 0x01, // repeat 1
			},
		},
		{
			name: "key_up",
			in:   Input{InputID: 2, Type: InputKey, PointerID: 0xFF, Keycode: 4, KeyDown: false, Repeat: 0},
			want: []byte{
				0x00, 0x00, 0x00, 0x02,
				0x05, 0xff, 0x00, 0x00,
				0x00, 0x00, 0x00, 0x04,
				0x01,       // action 1 (up)
				0x00, 0x00, // repeat 0
			},
		},
		{
			name: "scroll",
			in:   Input{InputID: 3, Type: InputScroll, PointerID: 0xFF, Flags: 1, XNorm: 1000, YNorm: 2000, ScrollDX: -100, ScrollDY: 200},
			want: []byte{
				0x00, 0x00, 0x00, 0x03,
				0x07, // type SCROLL
				0xff, 0x01, 0x00,
				0x03, 0xe8, // x_norm 1000
				0x07, 0xd0, // y_norm 2000
				0xff, 0x9c, // dx -100
				0x00, 0xc8, // dy 200
			},
		},
		{
			name: "text",
			in:   Input{InputID: 4, Type: InputText, PointerID: 0xFF, Text: "hi"},
			want: []byte{
				0x00, 0x00, 0x00, 0x04,
				0x06,       // type TEXT
				0xff, 0x00, // pointer_id 0xFF, flags 0
				0x00,       // reserved
				0x68, 0x69, // "hi"
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := EncodeInput(tc.in)
			if err != nil {
				t.Fatalf("EncodeInput: %v", err)
			}
			if !bytes.Equal(raw, tc.want) {
				t.Fatalf("bytes = % x, want % x", raw, tc.want)
			}
			got, err := DecodeInput(tc.want)
			if err != nil {
				t.Fatalf("DecodeInput golden: %v", err)
			}
			if !reflect.DeepEqual(got, tc.in) {
				t.Fatalf("golden decode mismatch:\n got %+v\nwant %+v", got, tc.in)
			}
		})
	}
}

func TestInputNonTextIgnoresText(t *testing.T) {
	in := Input{InputID: 1, Type: InputTouchDown, PointerID: 0, XNorm: 1, YNorm: 2, Pressure: 3, Text: "ignored"}
	raw, err := EncodeInput(in)
	if err != nil {
		t.Fatalf("EncodeInput: %v", err)
	}
	if len(raw) != 14 {
		t.Fatalf("encoded length %d, want 14", len(raw))
	}
	in.Text = ""
	got, err := DecodeInput(raw)
	if err != nil {
		t.Fatalf("DecodeInput: %v", err)
	}
	if !reflect.DeepEqual(got, in) {
		t.Fatalf("roundtrip mismatch: %+v vs %+v", got, in)
	}
}

func TestInputEncodeInvalid(t *testing.T) {
	invalid := []struct {
		name string
		in   Input
	}{
		{name: "zero_input_id", in: Input{InputID: 0, Type: InputTouchDown}},
		{name: "type_zero", in: Input{InputID: 1, Type: 0}},
		{name: "type_nine", in: Input{InputID: 1, Type: 9}},
		{name: "type_255", in: Input{InputID: 1, Type: 255}},
		{name: "touch_pointer_10", in: Input{InputID: 1, Type: InputTouchDown, PointerID: 10}},
		{name: "touch_move_pointer_255", in: Input{InputID: 1, Type: InputTouchMove, PointerID: 0xFF}},
		{name: "touch_up_pointer_10", in: Input{InputID: 1, Type: InputTouchUp, PointerID: 10}},
		{name: "touch_cancel_pointer_10", in: Input{InputID: 1, Type: InputTouchCancel, PointerID: 10}},
		{name: "text_empty", in: Input{InputID: 1, Type: InputText, Text: ""}},
		{name: "text_too_long", in: Input{InputID: 1, Type: InputText, Text: strings.Repeat("a", 257)}},
		{name: "text_invalid_utf8", in: Input{InputID: 1, Type: InputText, Text: "\xff\xfe"}},
		{name: "clipboard_empty", in: Input{InputID: 1, Type: InputClipboard, Text: ""}},
		{name: "clipboard_too_long", in: Input{InputID: 1, Type: InputClipboard, Text: strings.Repeat("b", 257)}},
		{name: "clipboard_invalid_utf8", in: Input{InputID: 1, Type: InputClipboard, Text: "ok\xc3"}},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := EncodeInput(tc.in); err == nil {
				t.Fatalf("EncodeInput(%s) succeeded, want error", tc.name)
			}
		})
	}
}

func TestInputDecodeInvalid(t *testing.T) {
	touch, err := EncodeInput(Input{InputID: 1, Type: InputTouchDown, PointerID: 1, XNorm: 2, YNorm: 3, Pressure: 4})
	if err != nil {
		t.Fatalf("EncodeInput touch: %v", err)
	}
	key, err := EncodeInput(Input{InputID: 2, Type: InputKey, PointerID: 0xFF, Keycode: 5, KeyDown: true})
	if err != nil {
		t.Fatalf("EncodeInput key: %v", err)
	}
	scroll, err := EncodeInput(Input{InputID: 3, Type: InputScroll, PointerID: 0xFF, ScrollDX: -1})
	if err != nil {
		t.Fatalf("EncodeInput scroll: %v", err)
	}
	text, err := EncodeInput(Input{InputID: 4, Type: InputText, PointerID: 0xFF, Text: "abc"})
	if err != nil {
		t.Fatalf("EncodeInput text: %v", err)
	}
	clone := func(src []byte) []byte {
		out := make([]byte, len(src))
		copy(out, src)
		return out
	}
	textHeader := func(body []byte) []byte {
		out := make([]byte, inputHeaderSize+len(body))
		binary.BigEndian.PutUint32(out[0:4], 9)
		out[4] = InputText
		out[5] = 0xFF
		copy(out[inputHeaderSize:], body)
		return out
	}

	cases := []struct {
		name string
		fn   func() []byte
	}{
		{name: "empty", fn: func() []byte { return nil }},
		{name: "len7", fn: func() []byte { return make([]byte, 7) }},
		{name: "header_only", fn: func() []byte { return touch[:inputHeaderSize] }},
		{name: "reserved_byte", fn: func() []byte { b := clone(touch); b[7] = 1; return b }},
		{name: "zero_input_id", fn: func() []byte { b := clone(touch); copy(b[0:4], []byte{0, 0, 0, 0}); return b }},
		{name: "type_zero", fn: func() []byte { b := clone(touch); b[4] = 0; return b }},
		{name: "type_nine", fn: func() []byte { b := clone(touch); b[4] = 9; return b }},
		{name: "touch_truncated", fn: func() []byte { return clone(touch[:len(touch)-1]) }},
		{name: "touch_trailing", fn: func() []byte { return append(clone(touch), 0) }},
		{name: "touch_pointer_10", fn: func() []byte { b := clone(touch); b[5] = 10; return b }},
		{name: "move_truncated", fn: func() []byte { b := clone(touch); b[4] = InputTouchMove; return b[:len(b)-1] }},
		{name: "up_trailing", fn: func() []byte { b := clone(touch); b[4] = InputTouchUp; return append(b, 0) }},
		{name: "cancel_pointer_10", fn: func() []byte { b := clone(touch); b[4] = InputTouchCancel; b[5] = 10; return b }},
		{name: "key_truncated", fn: func() []byte { return clone(key[:len(key)-1]) }},
		{name: "key_trailing", fn: func() []byte { return append(clone(key), 0) }},
		{name: "key_bad_action_2", fn: func() []byte { b := clone(key); b[12] = 2; return b }},
		{name: "key_bad_action_255", fn: func() []byte { b := clone(key); b[12] = 255; return b }},
		{name: "scroll_truncated", fn: func() []byte { return clone(scroll[:len(scroll)-1]) }},
		{name: "scroll_trailing", fn: func() []byte { return append(clone(scroll), 0) }},
		{name: "scroll_short", fn: func() []byte { return clone(scroll[:len(scroll)-2]) }},
		{name: "text_truncated_header", fn: func() []byte { return clone(text[:7]) }},
		{name: "text_empty_body", fn: func() []byte { return textHeader(nil) }},
		{name: "text_trailing_reserved_but_oversized", fn: func() []byte { return textHeader(bytes.Repeat([]byte{'a'}, 257)) }},
		{name: "text_invalid_utf8", fn: func() []byte { return textHeader([]byte{0xff, 0xfe}) }},
		{name: "text_incomplete_utf8", fn: func() []byte { return textHeader([]byte{'a', 0xc3}) }},
		{name: "text_reserved_byte", fn: func() []byte { b := clone(text); b[7] = 1; return b }},
		{name: "clipboard_empty_body", fn: func() []byte {
			b := textHeader(nil)
			b[4] = InputClipboard
			return b
		}},
		{name: "clipboard_invalid_utf8", fn: func() []byte {
			b := textHeader([]byte{0x80})
			b[4] = InputClipboard
			return b
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := DecodeInput(tc.fn()); err == nil {
				t.Fatalf("DecodeInput(%s) succeeded, want error", tc.name)
			}
		})
	}
}

func TestFeedbackRoundTripAndGoldenBytes(t *testing.T) {
	type roundTripCase struct {
		name string
		in   Feedback
		want []byte
	}
	cases := []roundTripCase{
		{
			name: "nack",
			in: Feedback{
				Type:    FeedbackNACK,
				FrameID: 7,
				Nacks:   []NackEntry{{GroupID: 0, ShardIndex: 1}, {GroupID: 2, ShardIndex: 3}},
			},
			want: []byte{
				0x01,                   // type NACK
				0x00, 0x00, 0x00, 0x07, // frame_id 7
				0x00, 0x02, // count 2
				0x00, 0x00, 0x00, 0x01, // (0,1)
				0x00, 0x02, 0x00, 0x03, // (2,3)
			},
		},
		{
			name: "pli",
			in:   Feedback{Type: FeedbackPLI, FrameID: 7},
			want: []byte{0x02, 0x00, 0x00, 0x00, 0x07},
		},
		{
			name: "stats",
			in: Feedback{
				Type:         FeedbackStats,
				RTTUS:        12000,
				DecodeUS:     8000,
				LossPermille: 50,
				FPSX100:      6000,
			},
			want: []byte{
				0x03,                   // type STATS
				0x00, 0x00, 0x2e, 0xe0, // rtt_us 12000
				0x00, 0x00, 0x1f, 0x40, // decode_us 8000
				0x00, 0x32, // loss_permille 50
				0x17, 0x70, // fps_x100 6000
			},
		},
		{
			name: "bitrate_request",
			in:   Feedback{Type: FeedbackBitrateRequest, BitrateKbps: 8000},
			want: []byte{0x04, 0x00, 0x00, 0x1f, 0x40},
		},
		{
			name: "input_ack",
			in:   Feedback{Type: FeedbackInputAck, InputID: 9},
			want: []byte{0x05, 0x00, 0x00, 0x00, 0x09},
		},
		{
			name: "keepalive",
			in:   Feedback{Type: FeedbackKeepalive},
			want: []byte{0x06},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := EncodeFeedback(tc.in)
			if err != nil {
				t.Fatalf("EncodeFeedback: %v", err)
			}
			if !bytes.Equal(raw, tc.want) {
				t.Fatalf("bytes = % x, want % x", raw, tc.want)
			}
			got, err := DecodeFeedback(tc.want)
			if err != nil {
				t.Fatalf("DecodeFeedback golden: %v", err)
			}
			if !reflect.DeepEqual(got, tc.in) {
				t.Fatalf("decoded = %+v, want %+v", got, tc.in)
			}
		})
	}
}

func TestFeedbackNackLimits(t *testing.T) {
	entries := make([]NackEntry, 256)
	for i := range entries {
		entries[i] = NackEntry{GroupID: uint16(i % 8), ShardIndex: uint16(i)}
	}
	in := Feedback{Type: FeedbackNACK, FrameID: 99, Nacks: entries}
	raw, err := EncodeFeedback(in)
	if err != nil {
		t.Fatalf("EncodeFeedback 256 entries: %v", err)
	}
	wantLen := 1 + 4 + 2 + 4*256
	if len(raw) != wantLen {
		t.Fatalf("encoded length %d, want %d", len(raw), wantLen)
	}
	got, err := DecodeFeedback(raw)
	if err != nil {
		t.Fatalf("DecodeFeedback 256 entries: %v", err)
	}
	if !reflect.DeepEqual(got, in) {
		t.Fatalf("256-entry NACK roundtrip mismatch")
	}

	tooMany := make([]NackEntry, 257)
	if _, err := EncodeFeedback(Feedback{Type: FeedbackNACK, Nacks: tooMany}); err == nil {
		t.Fatal("EncodeFeedback with 257 entries succeeded")
	}

	// Decode must reject a declared count above 256 even if body is truncated.
	over := make([]byte, 1+4+2)
	over[0] = FeedbackNACK
	binary.BigEndian.PutUint16(over[5:7], 257)
	if _, err := DecodeFeedback(over); err == nil {
		t.Fatal("DecodeFeedback with count 257 succeeded")
	}
	// Count claims 256 entries but body only holds 255.
	short := make([]byte, 1+4+2+4*255)
	short[0] = FeedbackNACK
	binary.BigEndian.PutUint16(short[5:7], 256)
	if _, err := DecodeFeedback(short); err == nil {
		t.Fatal("DecodeFeedback with truncated NACK body succeeded")
	}
}

func TestFeedbackEncodeInvalidType(t *testing.T) {
	for _, typ := range []byte{0, 7, 8, 255} {
		if _, err := EncodeFeedback(Feedback{Type: typ}); err == nil {
			t.Fatalf("EncodeFeedback type %d succeeded, want error", typ)
		}
	}
}

func TestFeedbackDecodeInvalid(t *testing.T) {
	validNack, err := EncodeFeedback(Feedback{Type: FeedbackNACK, FrameID: 1, Nacks: []NackEntry{{0, 1}}})
	if err != nil {
		t.Fatalf("EncodeFeedback nack: %v", err)
	}
	validStats, err := EncodeFeedback(Feedback{Type: FeedbackStats, RTTUS: 1, DecodeUS: 2, LossPermille: 3, FPSX100: 4})
	if err != nil {
		t.Fatalf("EncodeFeedback stats: %v", err)
	}
	clone := func(src []byte) []byte {
		out := make([]byte, len(src))
		copy(out, src)
		return out
	}
	withType := func(typ byte, body ...byte) []byte {
		return append([]byte{typ}, body...)
	}

	cases := []struct {
		name string
		raw  []byte
	}{
		{name: "empty", raw: nil},
		{name: "type_zero", raw: []byte{0}},
		{name: "type_seven", raw: []byte{7}},
		{name: "type_255", raw: []byte{255}},
		{name: "nack_no_body", raw: []byte{FeedbackNACK}},
		{name: "nack_short_body", raw: withType(FeedbackNACK, 0, 0, 0, 1)},
		{name: "nack_count_claims_more", raw: withType(FeedbackNACK, 0, 0, 0, 1, 0, 2, 0, 0, 0, 1)},
		{name: "nack_trailing", raw: append(clone(validNack), 0)},
		{name: "pli_empty_body", raw: []byte{FeedbackPLI}},
		{name: "pli_short_body", raw: withType(FeedbackPLI, 0, 0, 0)},
		{name: "pli_trailing", raw: withType(FeedbackPLI, 0, 0, 0, 7, 0)},
		{name: "stats_empty_body", raw: []byte{FeedbackStats}},
		{name: "stats_short_body", raw: withType(FeedbackStats, 0, 0, 0, 1, 0, 0, 0, 2)},
		{name: "stats_trailing", raw: append(clone(validStats), 0)},
		{name: "bitrate_empty_body", raw: []byte{FeedbackBitrateRequest}},
		{name: "bitrate_short_body", raw: withType(FeedbackBitrateRequest, 0, 0, 1)},
		{name: "bitrate_trailing", raw: withType(FeedbackBitrateRequest, 0, 0, 0x1f, 0x40, 0)},
		{name: "input_ack_empty_body", raw: []byte{FeedbackInputAck}},
		{name: "input_ack_short_body", raw: withType(FeedbackInputAck, 0, 0, 1)},
		{name: "input_ack_trailing", raw: withType(FeedbackInputAck, 0, 0, 0, 9, 0)},
		{name: "keepalive_trailing", raw: []byte{FeedbackKeepalive, 0}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := DecodeFeedback(tc.raw); err == nil {
				t.Fatalf("DecodeFeedback(%s) succeeded, want error", tc.name)
			}
		})
	}
}
