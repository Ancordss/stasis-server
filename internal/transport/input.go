package transport

import (
	"encoding/binary"
	"errors"
	"fmt"
	"unicode/utf8"
)

const (
	// Input event types (channel 3).
	InputTouchDown   byte = 1
	InputTouchMove   byte = 2
	InputTouchUp     byte = 3
	InputTouchCancel byte = 4
	InputKey         byte = 5
	InputText        byte = 6
	InputScroll      byte = 7
	InputClipboard   byte = 8

	inputHeaderSize   = 8
	inputMaxPointerID = 9
	inputMaxTextLen   = 256

	inputTouchBodySize  = 6 // x_norm u16, y_norm u16, pressure u16
	inputKeyBodySize    = 7 // keycode u32, action u8, repeat u16
	inputScrollBodySize = 8 // x_norm u16, y_norm u16, dx i16, dy i16
)

// Input is a client-to-server input event carried on channel 3.
type Input struct {
	InputID   uint32
	Type      byte
	PointerID byte
	Flags     byte
	XNorm     uint16
	YNorm     uint16
	Pressure  uint16
	Keycode   uint32
	KeyDown   bool
	Repeat    uint16
	Text      string
	ScrollDX  int16
	ScrollDY  int16
}

// EncodeInput validates and serializes an input event.
//
// Wire layout: 8-byte header [inputID u32, type u8, pointerID u8, flags u8,
// reserved 0], followed by a type-specific body:
//   - touch down/move/up/cancel: x_norm u16, y_norm u16, pressure u16 (6 bytes)
//   - key: keycode u32, action u8 (0 down, 1 up), repeat u16 (7 bytes)
//   - text/clipboard: UTF-8 bytes, 1..256 bytes
//   - scroll: x_norm u16, y_norm u16, dx i16, dy i16 (8 bytes)
func EncodeInput(in Input) ([]byte, error) {
	if in.InputID == 0 {
		return nil, errors.New("transport: input ID must be non-zero")
	}
	if in.Type < InputTouchDown || in.Type > InputClipboard {
		return nil, fmt.Errorf("transport: invalid input type %d", in.Type)
	}

	var body []byte
	switch in.Type {
	case InputTouchDown, InputTouchMove, InputTouchUp, InputTouchCancel:
		if in.PointerID > inputMaxPointerID {
			return nil, fmt.Errorf("transport: invalid touch pointer ID %d", in.PointerID)
		}
		body = make([]byte, inputTouchBodySize)
		binary.BigEndian.PutUint16(body[0:2], in.XNorm)
		binary.BigEndian.PutUint16(body[2:4], in.YNorm)
		binary.BigEndian.PutUint16(body[4:6], in.Pressure)
	case InputKey:
		body = make([]byte, inputKeyBodySize)
		binary.BigEndian.PutUint32(body[0:4], in.Keycode)
		if in.KeyDown {
			body[4] = 0
		} else {
			body[4] = 1
		}
		binary.BigEndian.PutUint16(body[5:7], in.Repeat)
	case InputText, InputClipboard:
		if len(in.Text) == 0 {
			return nil, errors.New("transport: input text is empty")
		}
		if len(in.Text) > inputMaxTextLen {
			return nil, fmt.Errorf("transport: input text length %d exceeds %d", len(in.Text), inputMaxTextLen)
		}
		if !utf8.ValidString(in.Text) {
			return nil, errors.New("transport: input text is not valid UTF-8")
		}
		body = []byte(in.Text)
	case InputScroll:
		body = make([]byte, inputScrollBodySize)
		binary.BigEndian.PutUint16(body[0:2], in.XNorm)
		binary.BigEndian.PutUint16(body[2:4], in.YNorm)
		binary.BigEndian.PutUint16(body[4:6], uint16(in.ScrollDX))
		binary.BigEndian.PutUint16(body[6:8], uint16(in.ScrollDY))
	}

	out := make([]byte, inputHeaderSize+len(body))
	binary.BigEndian.PutUint32(out[0:4], in.InputID)
	out[4] = in.Type
	out[5] = in.PointerID
	out[6] = in.Flags
	// out[7] reserved = 0
	copy(out[inputHeaderSize:], body)
	return out, nil
}

// DecodeInput parses and validates a channel 3 inner payload. Trailing bytes
// are rejected for all fixed-size event types.
func DecodeInput(payload []byte) (Input, error) {
	var in Input
	if len(payload) < inputHeaderSize {
		return in, fmt.Errorf("transport: input payload length %d too short", len(payload))
	}
	if payload[7] != 0 {
		return in, errors.New("transport: input header reserved byte must be zero")
	}
	in.InputID = binary.BigEndian.Uint32(payload[0:4])
	in.Type = payload[4]
	in.PointerID = payload[5]
	in.Flags = payload[6]
	if in.InputID == 0 {
		return in, errors.New("transport: input ID must be non-zero")
	}
	if in.Type < InputTouchDown || in.Type > InputClipboard {
		return in, fmt.Errorf("transport: invalid input type %d", in.Type)
	}
	body := payload[inputHeaderSize:]

	switch in.Type {
	case InputTouchDown, InputTouchMove, InputTouchUp, InputTouchCancel:
		if len(body) != inputTouchBodySize {
			return in, fmt.Errorf("transport: touch input body length %d, want %d", len(body), inputTouchBodySize)
		}
		if in.PointerID > inputMaxPointerID {
			return in, fmt.Errorf("transport: invalid touch pointer ID %d", in.PointerID)
		}
		in.XNorm = binary.BigEndian.Uint16(body[0:2])
		in.YNorm = binary.BigEndian.Uint16(body[2:4])
		in.Pressure = binary.BigEndian.Uint16(body[4:6])
	case InputKey:
		if len(body) != inputKeyBodySize {
			return in, fmt.Errorf("transport: key input body length %d, want %d", len(body), inputKeyBodySize)
		}
		in.Keycode = binary.BigEndian.Uint32(body[0:4])
		switch body[4] {
		case 0:
			in.KeyDown = true
		case 1:
			in.KeyDown = false
		default:
			return in, fmt.Errorf("transport: invalid key action %d", body[4])
		}
		in.Repeat = binary.BigEndian.Uint16(body[5:7])
	case InputText, InputClipboard:
		if len(body) == 0 {
			return in, errors.New("transport: input text is empty")
		}
		if len(body) > inputMaxTextLen {
			return in, fmt.Errorf("transport: input text length %d exceeds %d", len(body), inputMaxTextLen)
		}
		if !utf8.Valid(body) {
			return in, errors.New("transport: input text is not valid UTF-8")
		}
		in.Text = string(body)
	case InputScroll:
		if len(body) != inputScrollBodySize {
			return in, fmt.Errorf("transport: scroll input body length %d, want %d", len(body), inputScrollBodySize)
		}
		in.XNorm = binary.BigEndian.Uint16(body[0:2])
		in.YNorm = binary.BigEndian.Uint16(body[2:4])
		in.ScrollDX = int16(binary.BigEndian.Uint16(body[4:6]))
		in.ScrollDY = int16(binary.BigEndian.Uint16(body[6:8]))
	}
	return in, nil
}
