package bridge

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"github.com/emiago/diago"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

var numberPattern = regexp.MustCompile("^[+]?[0-9]{1,15}$")
var digitsPattern = regexp.MustCompile("^[0-9*#]{1,24}$")

func validNumber(v string) bool { return numberPattern.MatchString(v) }

type active struct {
	token                   string
	ctx                     context.Context
	cancel                  context.CancelFunc
	user                    int64
	direction, number, line string
	started, answered       time.Time
	media                   *MediaBridge
	tones                   sync.Mutex
	tone                    func(rune) error
}

func (s *Service) begin(parent context.Context, user int64, direction, number, line string) (*active, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return nil, context.Canceled
	}
	if parent.Err() != nil {
		return nil, parent.Err()
	}
	if s.current != nil {
		return nil, errors.New("line busy")
	}
	ctx, cancel := context.WithCancel(parent)
	a := &active{token: rand.Text(), ctx: ctx, cancel: cancel, user: user, direction: direction, number: number, line: line, started: time.Now()}
	s.work.Add(1)
	s.current = a
	if s.panel != nil {
		go s.panel(a.token, direction+" "+number+" • connecting")
	}
	if direction == "outgoing" {
		s.last = number
		s.lineName = line
	}
	return a, nil
}
func (s *Service) finish(a *active) {
	defer s.work.Done()
	a.cancel()
	s.mu.Lock()
	s.current = nil
	result := "missed"
	if !a.answered.IsZero() {
		result = time.Since(a.answered).Round(time.Second).String()
	}
	entry := fmt.Sprintf("%s %s %s [%s] %s", a.started.UTC().Format("01-02 15:04Z"), a.direction, s.contacts.Label(a.number), a.line, result)
	s.history = append([]string{entry}, s.history...)
	s.history = s.history[:min(20, len(s.history))]
	s.mu.Unlock()
	if s.notify != nil && result == "missed" {
		go s.notify(a.user, entry)
	}
}
func (s *Service) line(name string) (Config, bool) {
	cfg := s.cfg
	if name == "default" {
		return cfg, true
	}
	l, ok := cfg.Lines[name]
	cfg.SIPProvider = l.Provider
	cfg.SIPAuthUser = l.User
	cfg.SIPAuthPass = l.Password
	return cfg, ok
}
func (s *Service) Lines() []string {
	names := []string{"default"}
	for name := range s.cfg.Lines {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}
func (s *Service) registration(name, state string) {
	s.mu.Lock()
	old := s.registrations[name]
	s.registrations[name] = state
	s.mu.Unlock()
	if old != state && s.notify != nil && (state == "offline" || old == "offline") {
		go s.notify(s.cfg.TGUserID, "SIP "+name+" "+state)
	}
}
func (s *Service) Register(ctx context.Context, name string) {
	cfg, ok := s.line(name)
	if !ok {
		return
	}
	if cfg.SIPAuthUser == "" {
		s.registration(name, "static")
		return
	}
	retry := time.Second
	for ctx.Err() == nil {
		// A trusted host resolving to new addresses usually means the provider moved: end this
		// registration so the next REGISTER reaches the new server instead of waiting out the hour.
		rctx, moved := context.WithCancel(ctx)
		go func(ch <-chan struct{}) {
			select {
			case <-ch:
				moved()
			case <-rctx.Done():
			}
		}(s.trusted.changes())
		t, err := s.sip.RegisterTransaction(rctx, SIPRegisterRecipient(cfg), diago.RegisterOptions{Username: cfg.SIPAuthUser, Password: cfg.SIPAuthPass, Expiry: time.Hour})
		if err == nil {
			for _, h := range accountFrom(cfg) {
				t.Origin.AppendHeader(h)
			}
			err = t.Register(rctx)
		}
		if err == nil {
			s.registration(name, "registered")
			retry = time.Second
			err = t.QualifyLoop(rctx)
			if ctx.Err() != nil {
				moved()
				closeCtx, done := context.WithTimeout(context.Background(), 3*time.Second)
				_ = t.Unregister(closeCtx)
				done()
				return
			}
		}
		if ctx.Err() == nil && rctx.Err() != nil {
			moved()
			continue
		}
		moved()
		if ctx.Err() != nil {
			return
		}
		s.registration(name, "offline")
		s.logger.Warn("SIP registration failed", "line", name, "error", err, "retry", retry)
		select {
		case <-ctx.Done():
			return
		case <-time.After(retry):
		}
		retry = min(retry*2, time.Minute)
	}
}
func (s *Service) status() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var lines []string
	for _, name := range s.Lines() {
		lines = append(lines, name+" "+s.registrations[name])
	}
	state := "idle"
	if a := s.current; a != nil {
		state = fmt.Sprintf("%s %s [%s] ringing", a.direction, a.number, a.line)
		if b := a.media; b != nil {
			state = fmt.Sprintf("%s %s [%s] %s • RX %d packets, sequence gaps %d, queue %d ms, silent ticks %d, received tones %d", a.direction, a.number, a.line, time.Since(a.answered).Round(time.Second), b.received.Load(), b.missing.Load(), b.sipToTGBuffer.LenFrames()*10, b.underflows.Load(), b.tones.Load())
		}
	}
	return state + "\n" + strings.Join(lines, "\n")
}
func (s *Service) Command(ctx context.Context, user int64, text string) string {
	return s.command(ctx, user, text, "")
}
func (s *Service) Button(ctx context.Context, user int64, data string) string {
	token, key, ok := strings.Cut(data, ":")
	if !ok || token == "" {
		return "Expired"
	}
	if key == "end" {
		return s.command(ctx, user, "/hangup", token)
	}
	if len(key) != 1 || !digitsPattern.MatchString(key) {
		return "Invalid"
	}
	return s.command(ctx, user, "/dtmf "+key, token)
}
func (s *Service) command(ctx context.Context, user int64, text, token string) string {
	if user != s.cfg.TGUserID {
		return ""
	}
	f := strings.Fields(text)
	if len(f) == 0 {
		return ""
	}
	s.mu.Lock()
	a, last, line := s.current, s.last, s.lineName
	s.mu.Unlock()
	if token != "" && (a == nil || a.token != token) {
		return "Expired"
	}
	if line == "" {
		line = "default"
	}
	switch f[0] {
	case "/status":
		return s.status()
	case "/history":
		s.mu.Lock()
		defer s.mu.Unlock()
		if len(s.history) == 0 {
			return "No calls yet"
		}
		return strings.Join(s.history, "\n")
	case "/lines":
		return strings.Join(s.Lines(), ", ") + " • selected " + line
	case "/line":
		if len(f) != 2 {
			return "Usage /line name"
		}
		if _, ok := s.line(f[1]); !ok {
			return "Unknown line"
		}
		s.mu.Lock()
		s.lineName = f[1]
		s.mu.Unlock()
		return "Selected " + f[1]
	case "/hangup":
		if a == nil {
			return "Idle"
		}
		a.cancel()
		return "Hanging up"
	case "/dtmf":
		if len(f) != 2 || !digitsPattern.MatchString(f[1]) {
			return "Usage /dtmf 123#"
		}
		if a == nil {
			return "Idle"
		}
		a.tones.Lock()
		defer a.tones.Unlock()
		s.mu.Lock()
		send := a.tone
		s.mu.Unlock()
		if send == nil {
			return "DTMF unavailable"
		}
		for _, r := range f[1] {
			if a.ctx.Err() != nil || send(r) != nil {
				return "DTMF interrupted"
			}
		}
		return "Sent"
	case "/call", "/redial":
		if a != nil {
			return "Busy"
		}
		if f[0] == "/call" {
			if len(f) < 2 || len(f) > 3 {
				return "Usage /call +number [line]"
			}
			last = f[1]
			if len(f) == 3 {
				line = f[2]
			}
		} else if len(f) != 1 {
			return "Usage /redial"
		}
		if !validNumber(last) {
			return "Missing or invalid number"
		}
		if _, ok := s.line(line); !ok {
			return "Unknown line"
		}
		reserved, err := s.begin(ctx, user, "outgoing", last, line)
		if err != nil {
			return "Busy"
		}
		go func() {
			if err := s.runDial(reserved, false); err != nil {
				s.logger.Warn("dial", "error", err)
				if s.notify != nil {
					s.notify(user, "Call failed or cancelled")
				}
			}
		}()
		return "Dialing via " + line
	case "/help", "/start":
		return "/call +number [line] • /redial • /hangup • /dtmf 123# • /lines • /line name • /status • /history"
	}
	return ""
}

func (s *Service) Wait() {
	s.mu.Lock()
	s.stopped = true
	if s.current != nil {
		s.current.cancel()
	}
	s.mu.Unlock()
	s.work.Wait()
}
