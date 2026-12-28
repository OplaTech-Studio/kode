package procgroup

import (
	"bytes"
	"io"
	"syscall"
	"testing"
)

func TestPayloadReaderHandsOverSmallAndLargePayloads(t *testing.T) {
	for _, tc := range []struct {
		name     string
		payload  []byte
		wantType uint32
	}{
		{"fits in the pipe", []byte("a short secret payload"), syscall.S_IFIFO},
		{"overflows to an unlinked file", bytes.Repeat([]byte("z"), 1<<20), syscall.S_IFREG},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, err := payloadReader(tc.payload)
			if err != nil {
				t.Fatalf("payloadReader: %v", err)
			}
			var st syscall.Stat_t
			if err := syscall.Fstat(int(f.Fd()), &st); err != nil {
				t.Fatal(err)
			}
			if got := uint32(st.Mode) & syscall.S_IFMT; got != tc.wantType {
				t.Errorf("descriptor type = %o, want %o", got, tc.wantType)
			}
			if tc.wantType == syscall.S_IFREG && st.Nlink != 0 {
				t.Errorf("payload file has %d links, want an unlinked file", st.Nlink)
			}
			got, err := io.ReadAll(f)
			_ = f.Close()
			if err != nil {
				t.Fatalf("read payload: %v", err)
			}
			if !bytes.Equal(got, tc.payload) {
				t.Errorf("read %d bytes, want the %d written", len(got), len(tc.payload))
			}
		})
	}
}
