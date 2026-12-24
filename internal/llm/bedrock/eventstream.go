package bedrock

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"

	"github.com/OplaTech-Studio/kode/internal/llm/stream"
)

const (
	preludeBytes  = 12 // the lengths of the frame and of its headers, and their checksum
	checksumBytes = 4
	stringHeader  = 7
)

var errFrameHeaders = errors.New("event stream: malformed frame headers")

// readFrame reads one frame of application/vnd.amazon.eventstream, whose
// format is at https://smithy.io/2.0/aws/amazon-eventstream.html. It returns
// io.EOF only where a frame could begin. Of the headers it keeps those that are
// strings, the only ones Bedrock sends.
func readFrame(r io.Reader) (headers map[string]string, payload []byte, err error) {
	var prelude [preludeBytes]byte
	if _, err := io.ReadFull(r, prelude[:]); err != nil {
		return nil, nil, err
	}
	size, headerSize := binary.BigEndian.Uint32(prelude[0:]), binary.BigEndian.Uint32(prelude[4:])
	if crc32.ChecksumIEEE(prelude[:8]) != binary.BigEndian.Uint32(prelude[8:]) {
		return nil, nil, errors.New("event stream: the prelude checksum does not match")
	}
	if size < preludeBytes+checksumBytes || size > stream.MaxFrameBytes || headerSize > size-preludeBytes-checksumBytes {
		return nil, nil, fmt.Errorf("event stream: a frame of %d bytes with %d of headers", size, headerSize)
	}
	rest := make([]byte, size-preludeBytes)
	if _, err := io.ReadFull(r, rest); errors.Is(err, io.EOF) {
		return nil, nil, io.ErrUnexpectedEOF
	} else if err != nil {
		return nil, nil, err
	}
	body, sum := rest[:len(rest)-checksumBytes], rest[len(rest)-checksumBytes:]
	if crc32.Update(crc32.ChecksumIEEE(prelude[:]), crc32.IEEETable, body) != binary.BigEndian.Uint32(sum) {
		return nil, nil, errors.New("event stream: the frame checksum does not match")
	}
	headers, err = stringHeaders(body[:headerSize])
	return headers, body[headerSize:], err
}

func stringHeaders(b []byte) (map[string]string, error) {
	headers := map[string]string{}
	for len(b) > 0 {
		nameEnd := 1 + int(b[0])
		if nameEnd == 1 || nameEnd >= len(b) {
			return nil, errFrameHeaders
		}
		name, kind := string(b[1:nameEnd]), b[nameEnd]
		b = b[nameEnd+1:]
		size, err := headerValueSize(kind, b)
		if err != nil {
			return nil, err
		}
		if kind == stringHeader {
			headers[name] = string(b[2:size])
		}
		b = b[size:]
	}
	return headers, nil
}

// headerValueSize is how much of b the value of a header takes.
func headerValueSize(kind byte, b []byte) (int, error) {
	size := 0
	switch kind {
	case 0, 1: // true and false
	case 2, 3, 4, 5: // integers of 1, 2, 4 and 8 bytes
		size = 1 << (kind - 2)
	case 6, stringHeader: // bytes and text, after their length
		if len(b) < 2 {
			return 0, errFrameHeaders
		}
		size = 2 + int(binary.BigEndian.Uint16(b))
	case 8: // a time
		size = 8
	case 9: // a UUID
		size = 16
	default:
		return 0, errFrameHeaders
	}
	if size > len(b) {
		return 0, errFrameHeaders
	}
	return size, nil
}
