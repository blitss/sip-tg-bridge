package bridge

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"

	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gotgcalls/third_party/ntgcalls"
	"gotgcalls/third_party/ubot"

	"github.com/Laky-64/gologging"
	"github.com/emiago/diago"
	"github.com/emiago/diago/media"
	"github.com/emiago/diago/media/sdp"
	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"

	"gotgcalls/bridge/endpoints"
	"gotgcalls/bridge/pcm"
)

// NotifyFunc sends a text notification to the user (e.g. via Telegram message).
type NotifyFunc func(chatID int64, text string)

type Service struct {
	panel          func(string, string)
	stopped        bool
	work           sync.WaitGroup
	current        *active
	history        []string
	last, lineName string
	registrations  map[string]string
	cfg            Config
	sip            *diago.Diago
	tg             *ubot.Context
	logger         *slog.Logger
	mu             sync.Mutex
	tgSessions     map[int64]*endpoints.TgEndpoint

	authServer      *diago.DigestAuthServer
	tgFrameLogCount atomic.Int64
	notify          NotifyFunc
	contacts        *Contacts
	callerID        func(first, last string)
	trusted         *trustedHosts
}

func NewService(cfg Config, sip *diago.Diago, tg *ubot.Context, logger *slog.Logger, opts ...ServiceOption) *Service {
	if logger == nil {
		logger = slog.Default()
	}
	gologging.SetLevel(gologging.FatalLevel)
	gologging.GetLogger("ntgcalls").SetLevel(gologging.InfoLevel)

	var authServer *diago.DigestAuthServer
	if cfg.SIPAuthUser != "" && cfg.SIPAuthPass != "" {
		authServer = diago.NewDigestServer()
	}
	s := &Service{
		cfg:           cfg,
		sip:           sip,
		tg:            tg,
		logger:        logger,
		registrations: map[string]string{}, tgSessions: map[int64]*endpoints.TgEndpoint{},
		authServer: authServer,
		trusted:    newTrustedHosts(cfg.Trusted),
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

type ServiceOption func(*Service)

func WithPanel(f func(string, string)) ServiceOption { return func(s *Service) { s.panel = f } }

// WithCallerID sets a hook that names the gateway account after the caller for the length of
// an incoming call, so the phone's call screen shows who is calling; ("", "") restores it.
func WithCallerID(fn func(first, last string)) ServiceOption {
	return func(s *Service) { s.callerID = fn }
}

func WithContacts(c *Contacts) ServiceOption {
	return func(s *Service) { s.contacts = c }
}

func WithNotify(fn NotifyFunc) ServiceOption {
	return func(s *Service) {
		s.notify = fn
	}
}

func (s *Service) Start(ctx context.Context) error {
	s.trusted.run(ctx, s.logger)
	s.tg.OnFrame(s.handleTGFrame)
	s.tg.OnIncomingCall(func(_ *ubot.Context, id int64) {
		number, ok := s.cfg.Routes[id]
		if !ok {
			_ = s.tg.Stop(id)
			return
		}
		if err := s.incomingTelegram(ctx, id, number); err != nil {
			s.logger.Warn("incoming Telegram call", "error", err)
		}
	})
	return s.sip.Serve(ctx, func(d *diago.DialogServerSession) { s.receive(ctx, d) })
}
func (s *Service) receive(parent context.Context, d *diago.DialogServerSession) {
	if s.authorizeInboundSIP(d, s.logger) != nil {
		return
	}
	if s.validateSDPPolicy(d.InviteRequest.Body()) != nil {
		_ = d.Respond(488, "Unsupported SDP", nil)
		return
	}
	user := s.cfg.TGUserID
	if id := s.cfg.Destinations[d.ToUser()]; id > 0 {
		user = id
	}
	a, err := s.begin(parent, user, "incoming", d.FromUser(), "default")
	if err != nil {
		_ = d.Respond(486, "Busy Here", nil)
		return
	}
	defer s.finish(a)
	stop := context.AfterFunc(d.Context(), a.cancel)
	defer stop()
	_ = d.Trying()
	if d.Ringing() != nil {
		return
	}
	go s.notifyIncomingCall(user, d.FromUser(), d.ToUser())
	if s.callerID != nil {
		first, last := d.FromUser(), ""
		if name := s.contacts.Name(d.FromUser()); name != "" {
			first, last = name, d.FromUser()
		}
		s.callerID(first, last)
		defer s.callerID("", "")
	}
	setup, cancel := context.WithTimeout(a.ctx, s.cfg.EstablishTimeout)
	defer cancel()
	tg, err := s.startTGCall(setup, user, false)
	if err != nil {
		s.logger.Warn("incoming SIP call: Telegram leg failed", "from", d.FromUser(), "error", err, "sip_cancelled", d.Context().Err() != nil)
		if d.Context().Err() == nil {
			_ = d.Respond(480, "Telegram unavailable", nil)
		}
		return
	}
	defer tg.Close()
	if setup.Err() != nil || d.Context().Err() != nil {
		return
	}
	med, err := d.Answer(diago.AnswerOptions{Codecs: SIPCodecs(s.cfg)})
	if err != nil {
		s.logger.Warn("answer SIP", "error", err)
		return
	}
	defer med.Close()
	if err = s.bridge(a, med, tg, nil); err != nil {
		s.logger.Warn("bridge", "error", err)
	}
}
func (s *Service) incomingTelegram(parent context.Context, user int64, number string) error {
	a, err := s.begin(parent, user, "Telegram", number, "default")
	if err != nil {
		_ = s.tg.Stop(user)
		return err
	}
	return s.runDial(a, true)
}
func (s *Service) runDial(a *active, inbound bool) error {
	defer s.finish(a)
	user := a.user
	cfg, ok := s.line(a.line)
	if !ok {
		return errors.New("unknown line")
	}
	recipient, err := outboundURI(cfg, a.number)
	if err != nil {
		return err
	}
	setup, cancel := context.WithTimeout(a.ctx, cfg.EstablishTimeout)
	defer cancel()
	tg, err := s.startTGCall(setup, user, inbound)
	if err != nil {
		return err
	}
	defer tg.Close()
	go func() {
		select {
		case <-tg.Done():
			a.cancel()
		case <-a.ctx.Done():
		}
	}()
	d, err := s.sip.NewDialog(recipient, diago.NewDialogOptions{})
	if err != nil {
		return err
	}
	defer d.Close()
	opts := diago.InviteClientOptions{EarlyMediaDetect: cfg.EnableEarlyMedia, Username: cfg.SIPAuthUser, Password: cfg.SIPAuthPass, OnResponse: func(r *sip.Response) error {
		if len(r.Body()) != 0 && r.StatusCode < 300 {
			return s.validateSDPPolicy(r.Body())
		}
		return nil
	}}
	opts.Headers = accountFrom(cfg)
	if inbound {
		opts.Headers = append(opts.Headers, sip.NewHeader("X-TG-User-ID", strconv.FormatInt(user, 10)))
	}
	med, err := d.Invite(setup, opts)
	early := errors.Is(err, diago.ErrClientEarlyMedia)
	if err != nil && !early {
		return err
	}
	defer med.Close()
	stop := context.AfterFunc(d.Context(), a.cancel)
	defer stop()
	defer func() {
		if d.LoadState() >= sip.DialogStateEstablished && d.LoadState() < sip.DialogStateEnded {
			ctx, done := context.WithTimeout(context.Background(), 4*time.Second)
			defer done()
			if err := d.Hangup(ctx); err != nil {
				s.logger.Warn("SIP BYE", "error", err)
			}
		}
	}()
	ack := func() error {
		ctx, done := context.WithTimeout(context.Background(), 4*time.Second)
		defer done()
		return d.Ack(ctx)
	}
	var wait func() error
	if early {
		wait = func() error {
			if err := d.WaitAnswer(setup, med, sipgo.AnswerOptions{Username: cfg.SIPAuthUser, Password: cfg.SIPAuthPass}); err != nil {
				return err
			}
			return ack()
		}
	} else if err = ack(); err != nil {
		return err
	}
	return s.bridge(a, med, tg, wait)
}
func (s *Service) bridge(a *active, med *diago.DialogMedia, tg *endpoints.TgEndpoint, wait func() error) error {
	ep, err := endpoints.NewSipEndpoint(med, endpoints.SIPMediaConfig{JitterMinPackets: s.cfg.JitterMinPackets, FrameDuration: s.cfg.FrameDuration})
	if err != nil {
		return err
	}
	b, err := NewMediaBridge(a.ctx, s.logger, ep, tg, s.cfg.DriftTargetFrames, s.cfg.DriftMaxBurst)
	if err != nil {
		return err
	}
	b.Start()
	defer b.Stop()
	stop := context.AfterFunc(b.ctx, a.cancel)
	defer stop()
	if wait != nil {
		if err = wait(); err != nil {
			return err
		}
	}
	s.mu.Lock()
	a.answered = time.Now()
	a.media = b
	if s.panel != nil {
		go s.panel(a.token, a.number+" • connected")
	}
	if s.cfg.EnableDTMF && ep.TonePT >= 0 {
		if w, e := med.AudioWriterDTMF(); e == nil {
			a.tone = func(r rune) error { return ep.Sink.Tone(w.WriteDTMF, r) }
		}
	}
	s.mu.Unlock()
	defer func() { s.mu.Lock(); a.tone = nil; s.mu.Unlock(); a.tones.Lock(); a.tones.Unlock() }()
	select {
	case <-a.ctx.Done():
	case <-tg.Done():
	}
	return nil
}
func (s *Service) handleTGFrame(chatID int64, mode ntgcalls.StreamMode, device ntgcalls.StreamDevice, frames []ntgcalls.Frame) {
	count := s.tgFrameLogCount.Add(1)
	if count <= 5 {
		totalBytes := 0
		for _, f := range frames {
			totalBytes += len(f.Data)
		}
		s.logger.Info("tg frame received", "chat_id", chatID, "mode", mode, "device", device, "frame_count", len(frames), "total_bytes", totalBytes)
	}
	// Accept frames from PlaybackStream (receiving from TG)
	if mode != ntgcalls.PlaybackStream {
		return
	}
	session := s.getTGSession(chatID)
	if session == nil {
		return
	}
	session.PushSpeakerFrames(frames)
}

func (s *Service) startTGCall(ctx context.Context, chatID int64, inbound bool) (*endpoints.TgEndpoint, error) {
	session := s.ensureTGSession(chatID)

	capture := ntgcalls.MediaDescription{
		Microphone: &ntgcalls.AudioDescription{
			MediaSource:  ntgcalls.MediaSourceExternal,
			SampleRate:   uint32(s.cfg.SampleRate),
			ChannelCount: uint8(s.cfg.Channels),
			KeepOpen:     true,
		},
	}
	done, err := s.tg.Play(ctx, chatID, capture, inbound)
	if err != nil {
		if done == nil {
			s.removeTGSession(chatID)
		} else {
			session.Close()
		}
		return nil, err
	}
	go func() {
		select {
		case <-done:
			session.Close()
		case <-session.Done():
		}
	}()
	return session, nil
}

func (s *Service) ensureTGSession(chatID int64) *endpoints.TgEndpoint {
	s.mu.Lock()
	defer s.mu.Unlock()
	if session, ok := s.tgSessions[chatID]; ok {
		return session
	}
	frameSize := s.frameSize()
	session := endpoints.NewTgEndpoint(s.tg, chatID, frameSize, s.cfg.SampleRate, s.removeTGSession)
	s.tgSessions[chatID] = session
	return session
}

func (s *Service) getTGSession(chatID int64) *endpoints.TgEndpoint {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.tgSessions[chatID]
}

func (s *Service) removeTGSession(chatID int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.tgSessions, chatID)
}

func outboundURI(cfg Config, number string) (sip.Uri, error) {
	if !validNumber(number) {
		return sip.Uri{}, errors.New("invalid phone number")
	}
	u := SIPRegisterRecipient(cfg)
	u.User = number
	return u, nil
}
func (s *Service) frameSize() int {
	// TG external audio injection is most stable with 10ms PCM blocks.
	// We keep SIP ptime (FrameDuration) at e.g. 20ms, but we inject into TG at half that.
	tgFrameDuration := s.cfg.FrameDuration / 2
	format := pcm.AudioFormat{
		SampleRate: s.cfg.SampleRate,
		Channels:   s.cfg.Channels,
		FrameDur:   tgFrameDuration,
	}
	return format.FrameBytes()
}

func (s *Service) validateSDPPolicy(body []byte) error {
	if body == nil {
		return errors.New("missing SDP")
	}
	expectedPtime := int(s.cfg.FrameDuration / time.Millisecond)
	desc := sdp.SessionDescription{}
	if err := sdp.Unmarshal(body, &desc); err != nil {
		return err
	}
	attrs := desc.Values("a")
	_, _ = parseSDPTimeAttr(attrs, "ptime")
	maxptime, hasMaxPtime := parseSDPTimeAttr(attrs, "maxptime")
	// Only reject if the remote explicitly caps ptime below what we need.
	// A different ptime is just a suggestion and most codecs handle it fine.
	if hasMaxPtime && maxptime < expectedPtime {
		return errors.New("unsupported maxptime")
	}
	return nil
}

func parseSDPTimeAttr(attrs []string, key string) (int, bool) {
	prefix := key + ":"
	for _, attr := range attrs {
		if !strings.HasPrefix(attr, prefix) {
			continue
		}
		value := strings.TrimPrefix(attr, prefix)
		ptime, err := strconv.Atoi(strings.TrimSpace(value))
		if err == nil {
			return ptime, true
		}
	}
	return 0, false
}

func (s *Service) authorizeInboundSIP(dialog *diago.DialogServerSession, logger *slog.Logger) error {
	if s.trusted.configured() {
		source := dialog.InviteRequest.MessageData.Source()
		host, _, err := net.SplitHostPort(source)
		if err == nil && s.trusted.trusts(net.ParseIP(host)) {
			return nil
		}
		logger.Warn("rejected SIP call from untrusted source", "source", source, "from", dialog.FromUser(), "to", dialog.ToUser())
		_ = dialog.Respond(403, "Forbidden", nil)
		return errors.New("untrusted SIP source")
	}
	if s.authServer == nil {
		return nil
	}
	auth := diago.DigestAuth{
		Username: s.cfg.SIPAuthUser,
		Password: s.cfg.SIPAuthPass,
		Realm:    s.cfg.SIPAuthRealm,
	}
	if err := s.authServer.AuthorizeDialog(dialog, auth); err != nil {
		logger.Warn("sip auth failed", "error", err)
		return err
	}
	return nil
}

func (s *Service) notifyIncomingCall(chatID int64, from string, to string) {
	if s.notify == nil {
		return
	}
	msg := fmt.Sprintf("Incoming call from %s", s.contacts.Label(from))
	if to != "" {
		msg += fmt.Sprintf(" to %s", to)
	}
	s.notify(chatID, msg)
}

func SIPCodecs(cfg Config) []media.Codec {
	var codecs []media.Codec
	for _, c := range []media.Codec{media.CodecAudioOpus, media.CodecAudioG722, media.CodecAudioAlaw, media.CodecAudioUlaw} {
		if _, err := endpoints.AudioCodec(c); err == nil {
			codecs = append(codecs, c)
		}
	}
	if cfg.EnableDTMF {
		codecs = append(codecs, media.CodecTelephoneEvent8000)
	}
	return codecs
}
