package bridge

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"github.com/emiago/diago/media"
	msdk "github.com/livekit/media-sdk"
	"github.com/livekit/media-sdk/mixer"
	"github.com/livekit/protocol/logger"
	"github.com/pion/rtp"

	"gotgcalls/bridge/endpoints"
	"gotgcalls/bridge/pcm"
	"gotgcalls/bridge/pipeline"
	"gotgcalls/third_party/sonic"
)

type MediaBridge struct {
	received, missing, underflows, tones atomic.Uint64
	ctx                                  context.Context
	cancel                               context.CancelFunc
	logger                               *slog.Logger
	sipFormat                            pcm.AudioFormat
	tgFormat                             pcm.AudioFormat
	sip                                  *endpoints.SipEndpoint
	tg                                   *endpoints.TgEndpoint
	sipToTGBuffer                        *pcm.PCMPlayoutBuffer
	driftTarget                          int
	driftMaxBurst                        int
	wg                                   sync.WaitGroup

	// driftAcc accumulates how many 1-sample adjustments we should apply.
	// Positive => consume extra samples (shrink backlog), negative => consume fewer (grow backlog).
	driftAcc int
}

func NewMediaBridge(parent context.Context, logger *slog.Logger, sip *endpoints.SipEndpoint, tg *endpoints.TgEndpoint, driftTarget int, driftMaxBurst int) (*MediaBridge, error) {
	ctx, cancel := context.WithCancel(parent)
	if logger == nil {
		logger = slog.Default()
	}
	// NOTE: With media-sdk pipeline, decode/encode paths do their own resampling
	// via msdk.ResampleWriter, so we don't need explicit resamplers here.
	if driftTarget < 1 {
		driftTarget = 1
	}
	if driftMaxBurst < 1 {
		driftMaxBurst = 1
	}
	sipFormat := sip.Format()
	tgFormat := tg.Format()
	return &MediaBridge{
		ctx:       ctx,
		cancel:    cancel,
		logger:    logger,
		sipFormat: sipFormat,
		tgFormat:  tgFormat,
		sip:       sip,
		tg:        tg,
		// PCM playout buffer decouples bursty SIP decode from TG real-time pacing.
		sipToTGBuffer: pcm.NewPCMPlayoutBuffer(tgFormat.FrameBytes()),
		driftTarget:   driftTarget,
		driftMaxBurst: driftMaxBurst,
	}, nil
}

func (b *MediaBridge) Start() {
	b.logger.Info("media bridge starting",
		"sip_rate", b.sipFormat.SampleRate,
		"tg_rate", b.tgFormat.SampleRate,
		"sip_frame_size", b.sipFormat.FrameBytes(),
		"tg_frame_size", b.tgFormat.FrameBytes(),
	)
	b.wg.Add(3)
	go b.readSIP()
	go b.writeTG()
	go b.writeSIP()
}

func (b *MediaBridge) Stop() {
	b.logger.Info("media bridge stopping")
	b.cancel()
	if b.sip != nil {
		b.sip.Close()
	}
	b.wg.Wait()
	b.logger.Info("media bridge stopped")
}

func (b *MediaBridge) readSIP() {
	defer b.wg.Done()
	defer b.cancel()
	if b.sip == nil || b.sip.LKCodec == nil {
		b.logger.Warn("sip media not ready (no codec)")
		return
	}
	if b.sip.RTPReader() == nil {
		b.logger.Warn("sip rtp reader not available")
		return
	}

	// Build LiveKit-like pipeline: jitter -> silence filler -> codec decode -> TG playout buffer.
	pt := b.sip.Codec.PayloadTypeRecv()
	hc, err := pipeline.BuildSipDecodeChain(pipeline.SipDecodeConfig{
		Codec:         b.sip.LKCodec,
		PayloadType:   pt,
		InputChannels: b.sip.Channels,
		OutputFormat:  b.tgFormat,
		PlayoutBuffer: b.sipToTGBuffer,
		EnableJitter:  b.sip.EnableJitter,
		Log:           logger.GetLogger(),
	})
	if err != nil {
		b.logger.Warn("sip decode chain failed", "error", err)
		return
	}
	defer hc.Close()

	var lastTone uint32
	var hadTone bool
	var prev uint16
	var seen bool
	rtpBuf := make([]byte, media.RTPBufSize)
	pkt := &rtp.Packet{}
	for {
		select {
		case <-b.ctx.Done():
			return
		default:
		}

		*pkt = rtp.Packet{}
		_, err := b.sip.RTPReader().ReadRTP(rtpBuf, pkt)
		if err != nil {
			if !errors.Is(err, io.EOF) {
				b.logger.Warn("sip rtp read failed", "error", err)
			}
			return
		}

		if int(pkt.PayloadType) == b.sip.TonePT {
			var event media.DTMFEvent
			if media.DTMFDecode(pkt.Payload, &event) == nil && event.EndOfEvent && (!hadTone || lastTone != pkt.Timestamp) {
				hadTone = true
				lastTone = pkt.Timestamp
				b.tones.Add(1)
			}
		}
		if seen {
			if delta := pkt.SequenceNumber - prev; delta > 1 && delta < 32768 {
				b.missing.Add(uint64(delta - 1))
			}
		}
		seen = true
		prev = pkt.SequenceNumber
		if pkt.PayloadType != pt || len(pkt.Payload) == 0 {
			continue
		}
		b.received.Add(1) // IMPORTANT: jitter buffer keeps payload references; clone to avoid reuse bugs.
		payload := append([]byte(nil), pkt.Payload...)
		if err := hc.HandleRTP(&pkt.Header, payload); err != nil {
			b.logger.Warn("sip rtp handler failed", "error", err)
			return
		}
	}
}

func (b *MediaBridge) writeTG() {
	defer b.wg.Done()
	defer b.cancel()
	// TG external mic injection is done in 10ms steps.
	tgFrameDur := b.tgFormat.FrameDur
	b.logger.Info("writeTG goroutine started", "tg_frame_dur_ms", tgFrameDur.Milliseconds())
	ticker := time.NewTicker(tgFrameDur)
	defer ticker.Stop()
	frameBuf := make([]byte, b.tgFormat.FrameBytes())
	frameCount := 0
	realFrameCount := 0
	lastRealAt := time.Now()
	lastStatsAt := time.Now()
	lastUnderflowAt := time.Time{}
	var lastEnergy float64
	var adjPos, adjNeg uint64
	for {
		select {
		case <-b.ctx.Done():
			b.logger.Info("writeTG stopped", "frames_sent", frameCount, "real_frames", realFrameCount)
			return
		case <-ticker.C:
			backlog := b.sipToTGBuffer.LenFrames()
			// Drift control (LiveKit-like idea): avoid dropping whole frames.
			// Instead, apply tiny time-compression/expansion by +/-1 PCM16 sample
			// within an output frame to nudge backlog toward driftTarget.
			//
			// We still keep an emergency hard cap to avoid unbounded latency if
			// something goes very wrong.
			if backlog > b.driftTarget+200 {
				dropped := b.sipToTGBuffer.DropFrames(backlog - b.driftTarget)
				if dropped > 0 {
					b.logger.Warn("sip->tg emergency drop (hard cap)", "dropped_frames", dropped, "backlog_before", backlog, "target", b.driftTarget)
				}
				b.driftAcc = 0
				backlog = b.sipToTGBuffer.LenFrames()
			}

			// Accumulate error with hysteresis so we don't flap.
			errFrames := backlog - b.driftTarget
			if errFrames >= 2 {
				b.driftAcc += errFrames / 2
			} else if errFrames <= -2 {
				b.driftAcc += errFrames / 2 // negative
			}

			adjust := 0
			if b.driftAcc > 0 {
				adjust = 1
				b.driftAcc--
				adjPos++
			} else if b.driftAcc < 0 {
				adjust = -1
				b.driftAcc++
				adjNeg++
			}

			ok := b.sipToTGBuffer.ReadIntoAdjust(frameBuf, adjust)
			frameCount++
			if ok {
				realFrameCount++
				lastRealAt = time.Now()
				lastEnergy = pcm16leMonoEnergy(frameBuf)
			}
			// Emit periodic stats so we can see if TG "goes silent" because:
			// - we are underflowing (queue empty -> fallback silence), or
			// - upstream audio frames are effectively zero-energy.
			if time.Since(lastStatsAt) >= 5*time.Second {
				b.logger.Info("sip->tg stats",
					"frames_sent", frameCount,
					"real_frames", realFrameCount,
					"queue_len", b.sipToTGBuffer.LenFrames(),
					"drift_acc", b.driftAcc,
					"adj_pos", adjPos,
					"adj_neg", adjNeg,
					"ms_since_last_real", time.Since(lastRealAt).Milliseconds(),
					"last_energy", lastEnergy,
				)
				lastStatsAt = time.Now()
			}
			// Warn if we haven't seen non-fallback frames in a while.
			// Rate-limit to avoid log spam during long underflows.
			if time.Since(lastRealAt) >= 2*time.Second && time.Since(lastUnderflowAt) >= 2*time.Second {
				b.logger.Warn("sip->tg underflow (sending silence)",
					"ms_since_last_real", time.Since(lastRealAt).Milliseconds(),
					"queue_len", b.sipToTGBuffer.LenFrames(),
				)
				lastUnderflowAt = time.Now()
			}
			if frameCount == 1 {
				b.logger.Info("sip->tg sending started", "frame_size", len(frameBuf), "expected_size", b.tgFormat.FrameBytes(), "is_silence", !ok, "queue_len", b.sipToTGBuffer.LenFrames())
			}
			if realFrameCount == 1 && ok {
				b.logger.Info("sip->tg first real frame!", "total_sent", frameCount)
			}
			if err := b.tg.SendPCMFrame10ms(frameBuf); err != nil {
				b.logger.Warn("tg mic send failed", "error", err)
				return
			}
		}
	}
}

// pcm16leMonoEnergy computes a simple RMS-like energy metric for PCM16 LE mono.
// Returns 0 for silence, higher values for louder audio.
func pcm16leMonoEnergy(pcm []byte) float64 {
	if len(pcm) < 2 {
		return 0
	}
	var sum float64
	samples := 0
	for i := 0; i+1 < len(pcm); i += 2 {
		v := int16(uint16(pcm[i]) | uint16(pcm[i+1])<<8)
		f := float64(v) / 32768.0
		sum += f * f
		samples++
	}
	if samples == 0 {
		return 0
	}
	return math.Sqrt(sum / float64(samples))
}

func (b *MediaBridge) writeSIP() {
	defer b.wg.Done()
	defer b.cancel()
	if b.sip == nil || b.sip.LKCodec == nil {
		b.logger.Warn("sip media not ready (no codec)")
		return
	}
	if b.sip.RTPWriter() == nil {
		b.logger.Warn("sip rtp writer not available")
		return
	}

	// Telegram hands over audio in bursts; SIP wants an even 20ms RTP stream. This is how
	// livekit/sip feeds a room's audio to a SIP leg (pkg/sip/room.go): frames go into a mixer
	// input as they arrive and the mixer clocks out 20ms frames, keeping up to 100ms buffered,
	// re-buffering after starvation and catching up after scheduler stalls.
	out := b.sip.Sink.Encode(b.sip.LKCodec, b.tgFormat.SampleRate)
	defer out.Close()
	var w msdk.PCM16Writer = out
	if b.sip.Channels == 2 {
		w = monoToStereo{out}
	}
	stats := new(mixer.Stats)
	mix, err := mixer.NewMixer(w, 20*time.Millisecond, 1, mixer.WithStats(stats), mixer.WithOutputChannel())
	if err != nil {
		b.logger.Warn("tg->sip mixer failed", "error", err)
		return
	}
	defer mix.Stop()
	in := mix.NewInput()
	defer in.Close()

	// The two clocks never agree exactly and Telegram's arrive in bursts. Rather than let the
	// mixer drop audio when full or rebuffer with silence when empty, hold its backlog near
	// the level it starts playing at by changing Telegram audio's speed a few percent. Sonic
	// keeps the pitch (like the time-stretch in WebRTC's NetEQ and pjmedia's delay buffer).
	target := 3 * b.tgFormat.SampleRate / 50 // 60ms: the mixer's start threshold
	stretch := sonic.New(b.tgFormat.SampleRate, 1)
	defer stretch.Close()
	stretched := make(msdk.PCM16Sample, 4096)
	var speed float32 = 1

	report := time.NewTicker(5 * time.Second)
	defer report.Stop()
	var silent uint64
	for {
		select {
		case <-b.ctx.Done():
			b.logTGToSIP(stats, speed)
			return
		case <-report.C:
			// Mixes without input are silence sent to SIP (the /status "silent ticks").
			now := stats.Mixes.Load() - stats.MixedFrames.Load()
			b.underflows.Add(now - silent)
			silent = now
			b.logTGToSIP(stats, speed)
		case frame, ok := <-b.tg.SpeakerFrames():
			if !ok {
				return
			}
			level := int(stats.InputSamples.Load()) - int(stats.InputSamplesDropped.Load()) - int(stats.MixedSamples.Load())
			speed = driftSpeed(level, target)
			stretch.SetSpeed(speed)
			stretch.Write(pcm.PCM16BytesToSample(nil, frame))
			for n := stretch.Read(stretched); n > 0; n = stretch.Read(stretched) {
				if err := in.WriteSample(stretched[:n]); err != nil {
					b.logger.Warn("tg->sip write failed", "error", err)
					return
				}
			}
		}
	}
}

// driftSpeed maps the mixer backlog to a playback speed: 1 within a third of the target
// (20ms at 60ms) so steady audio passes through untouched, then proportional to the error,
// at most 8% either way, which listeners do not notice.
func driftSpeed(level, target int) float32 {
	e := float32(level-target) / float32(target)
	if e > -1.0/3 && e < 1.0/3 {
		return 1
	}
	return min(max(1+0.12*e, 0.92), 1.08)
}

func (b *MediaBridge) logTGToSIP(s *mixer.Stats, speed float32) {
	b.logger.Info("tg->sip stats",
		"speed", speed,
		"frames_in", s.InputFrames.Load(),
		"samples_dropped", s.InputSamplesDropped.Load(),
		"mixes", s.Mixes.Load(),
		"silent_mixes", s.Mixes.Load()-s.MixedFrames.Load(),
		"rebuffers", s.Restarts.Load(),
		"jump_mixes", s.JumpMixes.Load(),
		"blocked", s.BlockedMixes.Load(),
	)
}

// monoToStereo feeds the mono mixer into a two-channel SIP encoder (Opus negotiates 2 channels).
type monoToStereo struct{ msdk.PCM16Writer }

func (m monoToStereo) WriteSample(s msdk.PCM16Sample) error {
	st := make(msdk.PCM16Sample, 2*len(s))
	msdk.MonoToStereo(st, s)
	return m.PCM16Writer.WriteSample(st)
}
