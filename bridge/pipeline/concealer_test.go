package pipeline

import (
	"math"
	"testing"

	msdk "github.com/livekit/media-sdk"
	prtp "github.com/pion/rtp"
)

type pcmCapture struct{ frames []msdk.PCM16Sample }

func (c *pcmCapture) String() string  { return "capture" }
func (c *pcmCapture) SampleRate() int { return 48000 }
func (c *pcmCapture) Close() error    { return nil }
func (c *pcmCapture) WriteSample(s msdk.PCM16Sample) error {
	c.frames = append(c.frames, append(msdk.PCM16Sample(nil), s...))
	return nil
}
func (c *pcmCapture) HandleRTP(*prtp.Header, []byte) error { return nil }

// Lost SIP packets become concealment carrying on the voice; DTX gaps stay silent.
func TestLostPacketsAreConcealed(t *testing.T) {
	out := &pcmCapture{}
	cw := newConcealWriter(out)
	f := newSilenceFiller(out, cw, 8000, nil)
	tone := make(msdk.PCM16Sample, 960)
	for seq := uint16(0); seq < 10; seq++ {
		for i := range tone {
			tone[i] = int16(6000 * math.Sin(2*math.Pi*150*float64(int(seq)*960+i)/48000))
		}
		if err := cw.WriteSample(tone); err != nil { // what the decoder would write
			t.Fatal(err)
		}
		if err := f.HandleRTP(&prtp.Header{SequenceNumber: seq, Timestamp: uint32(seq) * 160}, nil); err != nil {
			t.Fatal(err)
		}
	}
	before := len(out.frames)
	if err := f.HandleRTP(&prtp.Header{SequenceNumber: 12, Timestamp: 12 * 160}, nil); err != nil {
		t.Fatal(err)
	}
	if got := len(out.frames) - before; got != 2 {
		t.Fatalf("%d frames concealed, want 2", got)
	}
	var e float64
	for _, v := range out.frames[before] {
		e += float64(v) * float64(v)
	}
	if math.Sqrt(e/960) < 1000 {
		t.Fatal("concealment is silence")
	}
	if err := cw.WriteSample(tone); err != nil { // packet 12 itself, decoded after the stand-ins
		t.Fatal(err)
	}
	before = len(out.frames)
	if err := f.HandleRTP(&prtp.Header{SequenceNumber: 13, Timestamp: 15 * 160}, nil); err != nil { // DTX: no seq gap
		t.Fatal(err)
	}
	for _, fr := range out.frames[before:] {
		for _, v := range fr {
			if v != 0 {
				t.Fatal("DTX gap not silent")
			}
		}
	}
}
