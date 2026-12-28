package procgroup

import (
	"testing"
)

// A stream write bigger than the ring keeps the newest bytes and reports the
// rest as dropped; an empty write changes nothing.
func TestRingBufferKeepsTheNewestBytesOfOversizedWrites(t *testing.T) {
	r := newRingBuffer(5)
	if n, err := r.Write(nil); err != nil || n != 0 || r.Total() != 0 {
		t.Fatalf("empty write = %d, %v, total %d", n, err, r.Total())
	}
	if _, err := r.Write([]byte("abc")); err != nil {
		t.Fatal(err)
	}
	if n, err := r.Write([]byte("0123456789")); err != nil || n != 10 {
		t.Fatalf("oversized write = %d, %v", n, err)
	}
	got, cursor, dropped := r.ReadSince(0)
	if string(got) != "56789" || cursor != 13 || dropped != 8 {
		t.Errorf("ReadSince(0) = %q, %d, %d; want %q, 13, 8", got, cursor, dropped, "56789")
	}
}

func TestRingBufferClampsOutOfRangeCursors(t *testing.T) {
	r := newRingBuffer(4)
	if _, err := r.Write([]byte("abcd")); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Write([]byte("efgh")); err != nil {
		t.Fatal(err)
	}
	got, cursor, dropped := r.ReadSince(-10)
	if string(got) != "efgh" || cursor != 8 || dropped != 4 {
		t.Errorf("ReadSince(-10) = %q, %d, %d; want %q, 8, 4", got, cursor, dropped, "efgh")
	}
	got, cursor, dropped = r.ReadSince(999)
	if got != nil || cursor != 8 || dropped != 0 {
		t.Errorf("ReadSince(999) = %q, %d, %d; want nil, 8, 0", got, cursor, dropped)
	}
}

func TestNewRingBufferWithoutSizeUsesTheBackgroundCap(t *testing.T) {
	r := newRingBuffer(0)
	if r.capBytes != MaxBackgroundOutputBytes {
		t.Errorf("capBytes = %d, want %d", r.capBytes, MaxBackgroundOutputBytes)
	}
}
