package bridge

import (
	"context"
	"fmt"
	"github.com/emiago/diago"
	"github.com/emiago/diago/media"
	msdk "github.com/livekit/media-sdk"
	"github.com/livekit/media-sdk/mixer"
	"github.com/pion/rtp"
	"gotgcalls/bridge/endpoints"
	"gotgcalls/bridge/pcm"
	"gotgcalls/bridge/pipeline"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestCommands(t *testing.T) {
	s := NewService(Config{TGUserID: 1, Lines: map[string]Line{"alt": {Provider: "example.org"}}}, nil, nil, nil)
	ctx := t.Context()
	a, err := s.begin(ctx, 1, "outgoing", "123", "default")
	if err != nil {
		t.Fatal(err)
	}
	defer s.finish(a)
	if _, err = s.begin(ctx, 2, "incoming", "", ""); err == nil {
		t.Fatal("overlap")
	}
	if s.Button(ctx, 1, "old:end") != "Expired" || s.Button(ctx, 2, a.token+":end") != "" {
		t.Fatal("wrong keypad")
	}
	if s.Command(ctx, 2, "/hangup") != "" || a.ctx.Err() != nil {
		t.Fatal("unauthorized control")
	}
	var got string
	a.tone = func(r rune) error { got += string(r); return nil }
	s.Command(ctx, 1, "/dtmf 12*#")
	s.Command(ctx, 1, "/dtmf 2x")
	if got != "12*#" {
		t.Fatal(got)
	}
	s.Command(ctx, 1, "/line alt")
	if !strings.Contains(s.Command(ctx, 1, "/lines"), "selected alt") {
		t.Fatal("line")
	}
	s.Command(ctx, 1, "/hangup")
	if a.ctx.Err() == nil {
		t.Fatal("still active")
	}
}
func TestBusyAndHistory(t *testing.T) {
	s := NewService(Config{TGUserID: 1}, nil, nil, nil)
	for range 25 {
		a, _ := s.begin(t.Context(), 1, "incoming", "123", "default")
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				if _, err := s.begin(t.Context(), 1, "incoming", "", ""); err == nil {
					t.Error("double booking")
				}
				s.status()
			})
		}
		wg.Wait()
		s.finish(a)
	}
	if len(s.history) != 20 || !strings.Contains(s.Command(t.Context(), 1, "/history"), "missed") {
		t.Fatal(s.history)
	}
}
func TestConfig(t *testing.T) {
	for _, tc := range []struct {
		extra string
		ok    bool
	}{{"inbound_routes: {42: '101'}", true}, {"inbound_routes: {42: 'oops'}", false}, {"call: {max_active_calls: 2}", false}, {"call: {establish_timeout: -1s}", false}, {"audio: {frame_ms: 10}", false}} {
		file := filepath.Join(t.TempDir(), "config")
		if err := os.WriteFile(file, []byte("telegram: {app_id: 1, app_hash: test, user_id: 42}\nsip: {provider_host: localhost}\n"+tc.extra), 0600); err != nil {
			t.Fatal(err)
		}
		c, e := LoadConfig(file)
		if (e == nil) != tc.ok {
			t.Fatal(tc.extra, e)
		}
		if tc.ok && c.Routes[42] != "101" {
			t.Fatal(c.Routes)
		}
	}
}
func TestDialValidation(t *testing.T) {
	for _, n := range []string{"", "1@evil", "+", "+12+3", "1234567890123456", "sip:123", "1 2"} {
		if _, e := outboundURI(Config{}, n); e == nil {
			t.Error(n)
		}
	}
	u, e := outboundURI(Config{SIPProvider: "localhost:5062", SIPTransport: "udp"}, "+123")
	if e != nil || u.User != "+123" || u.Port != 5062 {
		t.Fatal(u, e)
	}
}

type capture struct {
	mu      sync.Mutex
	packets []rtp.Packet
}

func (c *capture) WriteRTP(p *rtp.Packet) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.packets = append(c.packets, *p.Clone())
	return nil
}
func TestAudio(t *testing.T) {
	codecs := SIPCodecs(Config{})
	if len(codecs) < 3 {
		t.Fatal(codecs)
	}
	for _, codec := range codecs {
		t.Run(codec.Name, func(t *testing.T) {
			c, e := endpoints.AudioCodec(codec)
			if e != nil {
				t.Fatal(e)
			}
			wire := &capture{}
			w := media.NewRTPPacketWriter(wire, codec)
			defer w.ClockDisable()
			sink := &pipeline.PacketSink{Writer: w, Codec: codec}
			out := sink.Encode(c, 48000)
			buf := pcm.NewPCMPlayoutBuffer(960)
			decoder, e := pipeline.BuildSipDecodeChain(pipeline.SipDecodeConfig{Codec: c, PayloadType: codec.PayloadType, InputChannels: 1, OutputFormat: pcm.AudioFormat{SampleRate: 48000, Channels: 1, FrameDur: 10 * time.Millisecond}, PlayoutBuffer: buf})
			if e != nil {
				t.Fatal(e)
			}
			defer decoder.Close()
			samples := make(msdk.PCM16Sample, 960)
			for i := range samples {
				samples[i] = int16((i%100)*100 - 5000)
			}
			for range 16 {
				if e = out.WriteSample(samples); e != nil {
					t.Fatal(e)
				}
			}
			if e = out.Close(); e != nil {
				t.Fatal(e)
			}
			if len(wire.packets) < 10 {
				t.Fatal(len(wire.packets))
			}
			for i, p := range wire.packets {
				if i > 0 && p.Timestamp-wire.packets[i-1].Timestamp != codec.SampleTimestamp() {
					t.Fatal("clock")
				}
				if e = decoder.HandleRTP(&p.Header, p.Payload); e != nil {
					t.Fatal(e)
				}
			}
			if buf.LenFrames() < 18 {
				t.Fatal("missing PCM", buf.LenFrames())
			}
		})
	}
}
func TestStopBlockedRTP(t *testing.T) {
	sess := &media.MediaSession{Mode: "sendrecv", Codecs: []media.Codec{media.CodecAudioUlaw}, Laddr: net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)}}
	if e := sess.Init(); e != nil {
		t.Fatal(e)
	}
	defer sess.Close()
	med := &diago.DialogMedia{}
	med.InitMediaSession(sess, media.NewRTPPacketReader(sess, media.CodecAudioUlaw), media.NewRTPPacketWriter(sess, media.CodecAudioUlaw))
	ep, e := endpoints.NewSipEndpoint(med, endpoints.SIPMediaConfig{})
	if e != nil {
		t.Fatal(e)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	b := &MediaBridge{logger: slog.Default(), ctx: ctx, cancel: cancel, sip: ep}
	done := make(chan error, 1)
	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		_, err := ep.RTPReader().ReadRTP(make([]byte, 1500), &rtp.Packet{})
		done <- err
	}()
	go b.Stop()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("read succeeded")
		}
	case <-time.After(time.Second):
		t.Fatal(fmt.Errorf("blocked RTP"))
	}
}
func TestSamples(t *testing.T) {
	if _, e := os.Stat("../config.yaml"); os.IsNotExist(e) {
		t.Skip("examples excluded from container build context")
	}
	for _, path := range []string{"../config.yaml", "../deploy/bridge.yaml"} {
		cfg, e := LoadConfig(path)
		if e != nil {
			t.Fatal(e)
		}
		if cfg.RTPStart != 24000 || cfg.RTPEnd != 24099 || cfg.MaxActiveCalls != 1 || len(cfg.Trusted) != 1 {
			t.Fatal(path)
		}
	}
}

// Telegram delivers audio in bursts; the SIP side must still get an even 20ms RTP stream
// with nothing dropped and no silence once playing.
func TestTGToSIPBursts(t *testing.T) {
	codec := media.CodecAudioUlaw
	c, e := endpoints.AudioCodec(codec)
	if e != nil {
		t.Fatal(e)
	}
	wire := &capture{}
	w := media.NewRTPPacketWriter(wire, codec)
	defer w.ClockDisable()
	out := (&pipeline.PacketSink{Writer: w, Codec: codec}).Encode(c, 48000)
	st := new(mixer.Stats)
	mix, e := mixer.NewMixer(out, 20*time.Millisecond, 1, mixer.WithStats(st), mixer.WithOutputChannel())
	if e != nil {
		t.Fatal(e)
	}
	in := mix.NewInput()
	frame := make(msdk.PCM16Sample, 480) // 10ms at 48kHz
	for i := range frame {
		frame[i] = int16((i%48)*600 - 14000)
	}
	for range 25 { // 1s: four 10ms frames every 40ms
		for range 4 {
			if e = in.WriteSample(frame); e != nil {
				t.Fatal(e)
			}
		}
		time.Sleep(40 * time.Millisecond)
	}
	mix.Stop()
	if d := st.InputSamplesDropped.Load(); d != 0 {
		t.Fatal("dropped samples", d)
	}
	if r := st.Restarts.Load(); r > 1 { // one starvation when the input runs dry at the end
		t.Fatal("rebuffered mid-stream", r)
	}
	wire.mu.Lock() // the mixer goroutine may still be finishing its last write
	pkts := wire.packets
	wire.mu.Unlock()
	if len(pkts) < 40 {
		t.Fatal("packets", len(pkts))
	}
	for i, p := range pkts[1:] {
		if p.Timestamp-pkts[i].Timestamp != codec.SampleTimestamp() {
			t.Fatal("uneven RTP clock at", i)
		}
	}
}

func TestDriftSpeed(t *testing.T) {
	const target = 2880 // 60ms at 48kHz
	for _, c := range []struct {
		level int
		want  float32
	}{{target, 1}, {target + 900, 1}, {target - 900, 1}, {0, 0.92}, {3 * target, 1.08}} {
		if got := driftSpeed(c.level, target); got != c.want {
			t.Fatalf("level %d: speed %v, want %v", c.level, got, c.want)
		}
	}
	if s := driftSpeed(target+1500, target); s <= 1 || s >= 1.08 {
		t.Fatalf("40ms over target: speed %v, want a small speed-up", s)
	}
}

func TestAccountFromUsesPBXDomain(t *testing.T) {
	h := accountFrom(Config{SIPAuthUser: "100", SIPProvider: "pbx.example.net:5060"})
	if len(h) != 1 || h[0].Value() == "" || !strings.Contains(h[0].Value(), "<sip:100@pbx.example.net>;tag=") {
		t.Fatalf("From = %v", h)
	}
	if accountFrom(Config{SIPProvider: "10.0.0.1:5060"}) != nil {
		t.Fatal("static peer must keep the default From")
	}
}
