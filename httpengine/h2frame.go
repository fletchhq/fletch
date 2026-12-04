package httpengine

import (
	"encoding/binary"
	"fmt"
	"io"
)

const (
	frameData         = 0x0
	frameHeaders      = 0x1
	framePriority     = 0x2
	frameRSTStream    = 0x3
	frameSettings     = 0x4
	framePushPromise  = 0x5
	framePing         = 0x6
	frameGoAway       = 0x7
	frameWindowUpdate = 0x8
	frameContinuation = 0x9

	flagEndStream  = 0x1
	flagAck        = 0x1
	flagEndHeaders = 0x4
	flagPadded     = 0x8
	flagPriority   = 0x20

	settingHeaderTableSize      = 0x1
	settingEnablePush           = 0x2
	settingMaxConcurrentStreams = 0x3
	settingInitialWindowSize    = 0x4
	settingMaxFrameSize         = 0x5
	settingMaxHeaderListSize    = 0x6

	defaultMaxFrameSize = 16384
	maxFrameSizeLimit   = 1<<24 - 1
	defaultWindow       = 65535
	maxWindow           = 1<<31 - 1
	frameHeaderLen      = 9
)

// h2ErrCode is an RFC 9113 section 7 error code.
type h2ErrCode uint32

const (
	errCodeNo                 h2ErrCode = 0x0
	errCodeProtocol           h2ErrCode = 0x1
	errCodeInternal           h2ErrCode = 0x2
	errCodeFlowControl        h2ErrCode = 0x3
	errCodeStreamClosed       h2ErrCode = 0x5
	errCodeFrameSize          h2ErrCode = 0x6
	errCodeRefusedStream      h2ErrCode = 0x7
	errCodeCancel             h2ErrCode = 0x8
	errCodeCompression        h2ErrCode = 0x9
	errCodeEnhanceYourCalm    h2ErrCode = 0xb
	errCodeInadequateSecurity h2ErrCode = 0xc
)

// connError ends the whole connection with a GOAWAY.
type connError struct {
	code h2ErrCode
	msg  string
}

func (e connError) Error() string {
	return fmt.Sprintf("http2: connection error %d: %s", e.code, e.msg)
}

// streamError ends one stream with a RST_STREAM.
type streamError struct {
	id   uint32
	code h2ErrCode
}

func (e streamError) Error() string { return fmt.Sprintf("http2: stream %d error %d", e.id, e.code) }

type frameHeader struct {
	length   uint32
	typ      uint8
	flags    uint8
	streamID uint32
}

func readFrameHeader(r io.Reader, buf []byte) (frameHeader, error) {
	if _, err := io.ReadFull(r, buf[:frameHeaderLen]); err != nil {
		return frameHeader{}, err
	}
	return frameHeader{
		length:   uint32(buf[0])<<16 | uint32(buf[1])<<8 | uint32(buf[2]),
		typ:      buf[3],
		flags:    buf[4],
		streamID: binary.BigEndian.Uint32(buf[5:9]) & (1<<31 - 1),
	}, nil
}

func appendFrameHeader(b []byte, length int, typ, flags uint8, streamID uint32) []byte {
	return append(b, byte(length>>16), byte(length>>8), byte(length), typ, flags,
		byte(streamID>>24), byte(streamID>>16), byte(streamID>>8), byte(streamID))
}

// stripPadding removes the Pad Length octet and the padding of a PADDED
// frame's payload.
func stripPadding(p []byte, flags uint8) ([]byte, bool) {
	if flags&flagPadded == 0 {
		return p, true
	}
	if len(p) < 1 {
		return nil, false
	}
	pad := int(p[0])
	p = p[1:]
	if pad > len(p) {
		return nil, false
	}
	return p[:len(p)-pad], true
}
