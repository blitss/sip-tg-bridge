package pipeline

import (
	msdk "github.com/livekit/media-sdk"
	msdkrtp "github.com/livekit/media-sdk/rtp"

	"gotgcalls/third_party/plc"
)

// concealWriter sits between the SIP decoder and the Telegram playout. Every decoded frame
// becomes concealment history; frames lost on the SIP leg are replaced by a pitch-based
// substitute (ITU-T G.711 Appendix I) instead of the gap the playout would fill with silence.
type concealWriter struct {
	msdk.PCM16Writer
	plc   *plc.Concealer
	frame int // samples in 20ms at the writer's rate
}

func newConcealWriter(w msdk.PCM16Writer) *concealWriter {
	return &concealWriter{PCM16Writer: w, plc: plc.NewConcealer(w.SampleRate()), frame: w.SampleRate() / msdkrtp.DefFramesPerSec}
}

func (c *concealWriter) WriteSample(s msdk.PCM16Sample) error {
	c.plc.Good(s)
	return c.PCM16Writer.WriteSample(s)
}

// conceal writes stand-ins for n lost 20ms frames.
func (c *concealWriter) conceal(n int) error {
	for range n {
		if err := c.PCM16Writer.WriteSample(c.plc.Conceal(nil, c.frame)); err != nil {
			return err
		}
	}
	return nil
}
