package pipeline

import (
	"github.com/emiago/diago/media"
	msdk "github.com/livekit/media-sdk"
	"sync"
)

// One packetizer owns SSRC, timestamp and sequence for audio and telephone events.
type PacketSink struct {
	mu     sync.Mutex
	Writer *media.RTPPacketWriter
	Codec  media.Codec
	first  bool
}

func (s *PacketSink) String() string { return "SIP RTP" }
func (s *PacketSink) Close() error   { return nil }
func (s *PacketSink) WriteRaw(b []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.Writer.WriteSamples(b, s.Codec.SampleTimestamp(), !s.first, s.Codec.PayloadType)
	s.first = true
	return err
}
func (s *PacketSink) Tone(write func(rune) error, r rune) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return write(r)
}
func (s *PacketSink) Delay(n uint32) { s.mu.Lock(); defer s.mu.Unlock(); s.Writer.DelayTimestamp(n) }
func (s *PacketSink) Encode(codec msdk.AudioCodec, rate int) msdk.PCM16Writer {
	return msdk.ResampleWriter(codec.EncodeBytes(s), rate)
}
