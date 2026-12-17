package procgroup

import (
	"bytes"
	"strings"
	"syscall"
	"testing"
)

func TestPayloadFDRoundTripsThroughPipeOrUnlinkedFile(t *testing.T) {
	for _, tc := range []struct {
		name     string
		payload  []byte
		wantType uint32
	}{
		{"fits the pipe", []byte("KODE_API_KEY=sk-1\x00GH_TOKEN=gh"), syscall.S_IFIFO},
		// Larger than any pipe buffer (64 KiB on Linux and macOS).
		{"overflows to a file", bytes.Repeat([]byte("x"), 1<<20), syscall.S_IFREG},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fd, err := payloadFD(tc.payload)
			if err != nil {
				t.Fatalf("payloadFD: %v", err)
			}
			var st syscall.Stat_t
			if err := syscall.Fstat(fd, &st); err != nil {
				t.Fatal(err)
			}
			if got := uint32(st.Mode) & syscall.S_IFMT; got != tc.wantType {
				t.Errorf("descriptor type = %o, want %o", got, tc.wantType)
			}
			if tc.wantType == syscall.S_IFREG && st.Nlink != 0 {
				t.Errorf("payload file still has %d links; it must be unlinked before exec", st.Nlink)
			}
			got, err := ReadInheritedFD(fd, len(tc.payload))
			if err != nil {
				t.Fatalf("ReadInheritedFD: %v", err)
			}
			if !bytes.Equal(got, tc.payload) {
				t.Errorf("read %d bytes back, want the %d written", len(got), len(tc.payload))
			}
			if err := syscall.Close(fd); err == nil {
				t.Error("ReadInheritedFD left the descriptor open")
			}
		})
	}
}

func TestReadInheritedFDRejectsBadDescriptors(t *testing.T) {
	t.Run("stdio", func(t *testing.T) {
		if _, err := ReadInheritedFD(0, 10); err == nil {
			t.Error("ReadInheritedFD(0) read stdin")
		}
	})
	t.Run("over the limit", func(t *testing.T) {
		fd, err := payloadFD([]byte(strings.Repeat("y", 100)))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ReadInheritedFD(fd, 99); err == nil {
			t.Error("ReadInheritedFD accepted more than maxBytes")
		}
	})
	t.Run("not open", func(t *testing.T) {
		if _, err := ReadInheritedFD(1<<20, 10); err == nil {
			t.Error("ReadInheritedFD accepted a closed descriptor")
		}
	})
}
