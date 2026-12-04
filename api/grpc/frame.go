package grpc

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
)

// MaxMessageSize is the largest message, in bytes, that is read from a gRPC
// call, as it is by default in other gRPC implementations.
const MaxMessageSize = 4 << 20

// isGRPC reports whether the content type is that of gRPC with protobuf.
func isGRPC(contentType string) bool {
	contentType, _, _ = strings.Cut(contentType, ";")
	contentType = strings.ToLower(strings.TrimSpace(contentType))
	return contentType == "application/grpc" || contentType == "application/grpc+proto"
}

// appendFrame appends msg to b as a length-prefixed, uncompressed message.
func appendFrame(b, msg []byte) []byte {
	b = append(b, 0)
	b = binary.BigEndian.AppendUint32(b, uint32(len(msg)))
	return append(b, msg...)
}

// readFrame reads a length-prefixed message from r, decompressing it with the
// given grpc-encoding if it is compressed. The message is nil (and not just
// empty) if r ends before a message begins.
func readFrame(r io.Reader, encoding string) ([]byte, *Status) {
	var header [5]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		if err == io.EOF {
			return nil, nil
		}
		return nil, &Status{Code: Internal, Message: "reading message: " + err.Error(), err: err}
	}
	size := binary.BigEndian.Uint32(header[1:])
	if size > MaxMessageSize {
		return nil, &Status{Code: ResourceExhausted, Message: fmt.Sprintf("message of %d bytes is larger than %d", size, MaxMessageSize)}
	}
	msg := make([]byte, size)
	if _, err := io.ReadFull(r, msg); err != nil {
		return nil, &Status{Code: Internal, Message: "reading message: " + err.Error(), err: err}
	}
	switch header[0] {
	case 0:
		return msg, nil
	case 1:
		switch strings.TrimSpace(encoding) {
		case "gzip":
			zr, err := gzip.NewReader(bytes.NewReader(msg))
			if err != nil {
				return nil, &Status{Code: Internal, Message: "decompressing message: " + err.Error(), err: err}
			}
			msg, err := io.ReadAll(io.LimitReader(zr, MaxMessageSize+1))
			if err != nil {
				return nil, &Status{Code: Internal, Message: "decompressing message: " + err.Error(), err: err}
			}
			if len(msg) > MaxMessageSize {
				return nil, &Status{Code: ResourceExhausted, Message: fmt.Sprintf("decompressed message is larger than %d bytes", MaxMessageSize)}
			}
			return msg, nil
		case "", "identity":
			return nil, &Status{Code: Internal, Message: "compressed message without a grpc-encoding"}
		default:
			return nil, &Status{Code: Unimplemented, Message: fmt.Sprintf("grpc-encoding %q is not supported", encoding)}
		}
	}
	return nil, &Status{Code: Internal, Message: fmt.Sprintf("invalid message flags %d", header[0])}
}

// parseTimeout parses a grpc-timeout header.
func parseTimeout(s string) (time.Duration, bool) {
	if len(s) < 2 || len(s) > 9 {
		return 0, false
	}
	n, err := strconv.ParseInt(s[:len(s)-1], 10, 64)
	if err != nil || n < 0 {
		return 0, false
	}
	var unit time.Duration
	switch s[len(s)-1] {
	case 'H':
		unit = time.Hour
	case 'M':
		unit = time.Minute
	case 'S':
		unit = time.Second
	case 'm':
		unit = time.Millisecond
	case 'u':
		unit = time.Microsecond
	case 'n':
		unit = time.Nanosecond
	default:
		return 0, false
	}
	if n > int64(1<<63-1)/int64(unit) {
		return 1<<63 - 1, true
	}
	return time.Duration(n) * unit, true
}

// formatTimeout formats a grpc-timeout header, which has at most eight
// digits, rounding up to the smallest unit that can hold the duration.
func formatTimeout(d time.Duration) string {
	const max = 99999999
	for _, unit := range []struct {
		size time.Duration
		name string
	}{
		{time.Nanosecond, "n"}, {time.Microsecond, "u"}, {time.Millisecond, "m"},
		{time.Second, "S"}, {time.Minute, "M"}, {time.Hour, "H"},
	} {
		n := (d + unit.size - 1) / unit.size
		if n <= max {
			return strconv.FormatInt(int64(n), 10) + unit.name
		}
	}
	return strconv.Itoa(max) + "H"
}
