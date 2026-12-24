package bedrock

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"io"
	"runtime"
	"strings"
	"testing"
	"testing/iotest"
)

// The frames that the AWS SDK for Go publishes with its own decoder:
// github.com/aws/aws-sdk-go-v2/aws/protocol/eventstream/testdata/encoded.
var publishedFrames = map[string]string{
	"positive/all_headers":            "AAAAzAAAAK8PrmTKCmV2ZW50LXR5cGUEAACgDAxjb250ZW50LXR5cGUHABBhcHBsaWNhdGlvbi9qc29uCmJvb2wgZmFsc2UBCWJvb2wgdHJ1ZQAEYnl0ZQLPCGJ5dGUgYnVmBgAUSSdtIGEgbGl0dGxlIHRlYXBvdCEJdGltZXN0YW1wCAAAAAAAhF/tBWludDE2AwAqBWludDY0BQAAAAACh1eyBHV1aWQJAQIDBAUGBwgJCgsMDQ4PEHsnZm9vJzonYmFyJ32rpfEM",
	"positive/empty_message":          "AAAAEAAAAAAFwkjrfZjI/w==",
	"positive/int32_header":           "AAAALQAAABBBxCS4CmV2ZW50LXR5cGUEAACgDHsnZm9vJzonYmFyJ3029ICg",
	"positive/payload_no_headers":     "AAAAHQAAAAD9Uoxaeydmb28nOidiYXInfcNlOTY=",
	"positive/payload_one_str_header": "AAAAPQAAACAH/YOWDGNvbnRlbnQtdHlwZQcAEGFwcGxpY2F0aW9uL2pzb257J2Zvbyc6J2Jhcid9jZwIsQ==",
	"negative/corrupted_header_len":   "AAAAPQAAACEH/YOWDGNvbnRlbnQtdHlwZQcAEGFwcGxpY2F0aW9uL2pzb257J2Zvbyc6J2Jhcid9jZwIsQ==",
	"negative/corrupted_headers":      "AAAAPQAAACAH/YOWDGNvbnRlbnQtdHlwZQcAEGFwcGxpY2F0aW9uL2pzb257YWZvbyc6J2Jhcid9jZwIsQ==",
	"negative/corrupted_length":       "AAAAPgAAACAH/YOWDGNvbnRlbnQtdHlwZQcAEGFwcGxpY2F0aW9uL2pzb257J2Zvbyc6J2Jhcid9jZwIsQ==",
	"negative/corrupted_payload":      "AAAAHQAAAAD9UoxaWydmb28nOidiYXInfcNlOTY=",
}

func publishedFrame(t testing.TB, name string) []byte {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(publishedFrames[name])
	if err != nil || len(raw) == 0 {
		t.Fatalf("frame %q: %v", name, err)
	}
	return raw
}

// frame encodes a frame of string headers, given as name and value in turns.
func frame(payload string, headers ...string) []byte {
	var h []byte
	for i := 0; i < len(headers); i += 2 {
		h = append(append(h, byte(len(headers[i]))), headers[i]...)
		h = append(binary.BigEndian.AppendUint16(append(h, 7), uint16(len(headers[i+1]))), headers[i+1]...)
	}
	return rawFrame(h, payload)
}

func rawFrame(headers []byte, payload string) []byte {
	out := binary.BigEndian.AppendUint32(nil, uint32(16+len(headers)+len(payload)))
	out = binary.BigEndian.AppendUint32(out, uint32(len(headers)))
	out = binary.BigEndian.AppendUint32(out, crc32.ChecksumIEEE(out))
	out = append(append(out, headers...), payload...)
	return binary.BigEndian.AppendUint32(out, crc32.ChecksumIEEE(out))
}

func TestReadFramePublishedVectors(t *testing.T) {
	t.Parallel()
	const payload = "{'foo':'bar'}"
	for name, want := range map[string]struct{ payload, contentType, err string }{
		"positive/all_headers":            {payload, "application/json", ""},
		"positive/empty_message":          {"", "", ""},
		"positive/int32_header":           {payload, "", ""},
		"positive/payload_no_headers":     {payload, "", ""},
		"positive/payload_one_str_header": {payload, "application/json", ""},
		"negative/corrupted_header_len":   {err: "prelude checksum"},
		"negative/corrupted_length":       {err: "prelude checksum"},
		"negative/corrupted_headers":      {err: "frame checksum"},
		"negative/corrupted_payload":      {err: "frame checksum"},
	} {
		raw := publishedFrame(t, name)
		// Whole, and byte by byte: a frame may be split anywhere.
		for _, r := range []io.Reader{bytes.NewReader(raw), iotest.OneByteReader(bytes.NewReader(raw))} {
			headers, got, err := readFrame(r)
			if want.err != "" {
				if err == nil || !strings.Contains(err.Error(), want.err) {
					t.Errorf("%s: err = %v, want %q", name, err, want.err)
				}
				continue
			}
			if err != nil || string(got) != want.payload || headers["content-type"] != want.contentType {
				t.Errorf("%s: headers = %q, payload = %q, err = %v", name, headers, got, err)
			}
			if _, _, err := readFrame(r); !errors.Is(err, io.EOF) {
				t.Errorf("%s: after the last frame: err = %v, want io.EOF", name, err)
			}
		}
	}
	if got := frame(payload, "content-type", "application/json"); !bytes.Equal(got, publishedFrame(t, "positive/payload_one_str_header")) {
		t.Errorf("the encoder of these tests makes %x", got)
	}
}

func TestReadFrameRefusesHostileFrames(t *testing.T) {
	t.Parallel()
	prelude := func(total, headers uint32) []byte {
		out := binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint32(nil, total), headers)
		return binary.BigEndian.AppendUint32(out, crc32.ChecksumIEEE(out))
	}
	whole := publishedFrame(t, "positive/payload_one_str_header")
	for name, raw := range map[string][]byte{
		"shorter than its own prelude": prelude(15, 0),
		"longer than allowed":          prelude(1<<32-1, 0),
		"more headers than frame":      prelude(64, 49),
		"a header without a name":      rawFrame([]byte{0, 7, 0, 0}, ""),
		"a name that is cut":           rawFrame([]byte{9, 'a'}, ""),
		"a header without a type":      rawFrame([]byte{1, 'a'}, ""),
		"an unknown type":              rawFrame([]byte{1, 'a', 10}, ""),
		"a number that is cut":         rawFrame([]byte{1, 'a', 5, 0}, ""),
		"a length that is cut":         rawFrame([]byte{1, 'a', 7, 0}, ""),
		"a string that is cut":         rawFrame([]byte{1, 'a', 7, 0, 9, 'x'}, ""),
	} {
		if _, _, err := readFrame(bytes.NewReader(raw)); err == nil || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			t.Errorf("%s: err = %v, want a refusal", name, err)
		}
	}
	for cut := 1; cut < len(whole); cut++ {
		if _, _, err := readFrame(bytes.NewReader(whole[:cut])); !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("cut after %d bytes: err = %v, want io.ErrUnexpectedEOF", cut, err)
		}
	}
}

func FuzzReadFrame(f *testing.F) {
	for name := range publishedFrames {
		f.Add(publishedFrame(f, name))
	}
	f.Add(frame(`{"message":"slow down"}`, ":message-type", "exception", ":exception-type", "throttlingException"))
	f.Fuzz(func(t *testing.T, raw []byte) {
		// The fuzzer does not find checksums, so it also gets them for free.
		for _, in := range [][]byte{raw, rawFrame(raw, ""), rawFrame(raw[:len(raw)/2], string(raw[len(raw)/2:]))} {
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			r := bytes.NewReader(in)
			for {
				if _, _, err := readFrame(r); err != nil {
					break
				}
			}
			runtime.ReadMemStats(&after)
			if grown := after.TotalAlloc - before.TotalAlloc; grown > 8<<20+64*uint64(len(in)) {
				t.Fatalf("%d bytes made it allocate %d", len(in), grown)
			}
		}
	})
}
