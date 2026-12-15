package pcm

import "testing"

func TestBoundedDrift(t *testing.T) {
	b := NewPCMPlayoutBuffer(960)
	data := make([]byte, 960)
	for i := range 360000 {
		data[0] = byte(i)
		b.WriteFrame(data)
		if i%101 == 0 {
			b.WriteFrame(data)
		}
		if !b.ReadIntoAdjust(data, (i%3)-1) {
			t.Fatal(i)
		}
		if b.LenFrames() > 50 {
			t.Fatal("unbounded")
		}
	}
}
