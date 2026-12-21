// Package ubot manages Telegram private calls. Each native call uses a unique
// local key so delayed callbacks cannot tear down a later call to the same user.
package ubot

import (
	"context"
	"errors"
	"fmt"
	tg "github.com/amarnathcjd/gogram/telegram"
	nt "gotgcalls/third_party/ntgcalls"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"
)

type call struct {
	user, key int64
	peer      atomic.Pointer[tg.InputPhoneCall]
	incoming  *tg.PhoneCallRequested
	answer    chan tg.PhoneCall
	connected chan struct{}
	done      chan struct{}
	rx, tx    chan []byte
	once      sync.Once
	native    sync.Mutex
	created   bool
}

func (p *call) end() { p.once.Do(func() { close(p.done) }) }
func (p *call) queue(q chan []byte, b []byte) {
	select {
	case q <- b:
	default:
		p.end()
	}
}

type Context struct {
	app      *tg.Client
	binding  *nt.Client
	mu       sync.Mutex
	calls    map[int64]*call
	next     int64
	incoming func(*Context, int64)
	frame    nt.FrameCallback
	closed   bool
}

func (c *Context) reserve(user int64, in *tg.PhoneCallRequested) *call {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.calls[user] != nil {
		return nil
	}
	c.next++
	p := &call{user: user, key: c.next, incoming: in, answer: make(chan tg.PhoneCall, 1), connected: make(chan struct{}, 1), done: make(chan struct{}), rx: make(chan []byte, 128), tx: make(chan []byte, 128)}
	if in != nil {
		p.peer.Store(&tg.InputPhoneCall{ID: in.ID, AccessHash: in.AccessHash})
	}
	c.calls[user] = p
	return p
}
func (c *Context) find(user, key, id int64) *call {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, p := range c.calls {
		peer := p.peer.Load()
		if user != 0 && p.user == user || key != 0 && p.key == key || id != 0 && peer != nil && peer.ID == id {
			return p
		}
	}
	return nil
}
func (c *Context) OnIncomingCall(f func(*Context, int64)) { c.mu.Lock(); c.incoming = f; c.mu.Unlock() }
func (c *Context) OnFrame(f nt.FrameCallback)             { c.mu.Lock(); c.frame = f; c.mu.Unlock() }
func NewInstance(app *tg.Client) *Context {
	c := &Context{app: app, binding: nt.NTgCalls(), calls: make(map[int64]*call)}
	c.binding.OnFrame(func(k int64, m nt.StreamMode, d nt.StreamDevice, frames []nt.Frame) {
		if p := c.find(0, k, 0); p != nil {
			c.mu.Lock()
			f := c.frame
			c.mu.Unlock()
			if f != nil {
				f(p.user, m, d, frames)
			}
		}
	})
	c.binding.OnSignal(func(k int64, b []byte) {
		if p := c.find(0, k, 0); p != nil {
			p.queue(p.tx, b)
		}
	})
	c.binding.OnConnectionChange(func(k int64, n nt.NetworkInfo) {
		if p := c.find(0, k, 0); p != nil {
			slog.Info("tg: connection state", "user", p.user, "state", n.State)
			switch n.State {
			case nt.Connected:
				select {
				case p.connected <- struct{}{}:
				default:
				}
			case nt.Closed, nt.Failed, nt.Timeout:
				p.end()
			}
		}
	})
	c.binding.OnStreamEnd(func(k int64, s nt.StreamType, _ nt.StreamDevice) {
		if p := c.find(0, k, 0); p != nil && s == nt.AudioStream {
			p.end()
		}
	})
	app.AddRawHandler(&tg.UpdatePhoneCallSignalingData{}, func(u tg.Update, _ *tg.Client) error {
		v := u.(*tg.UpdatePhoneCallSignalingData)
		if p := c.find(0, 0, v.PhoneCallID); p != nil {
			p.queue(p.rx, v.Data)
		}
		return nil
	})
	app.AddRawHandler(&tg.UpdatePhoneCall{}, func(u tg.Update, _ *tg.Client) error {
		var p *call
		v := u.(*tg.UpdatePhoneCall).PhoneCall
		switch a := v.(type) {
		case *tg.PhoneCallRequested:
			if c.find(0, 0, a.ID) != nil {
				return nil
			}
			p = c.reserve(a.AdminID, a)
			c.mu.Lock()
			f := c.incoming
			c.mu.Unlock()
			if p == nil {
				c.discard(&tg.InputPhoneCall{ID: a.ID, AccessHash: a.AccessHash})
			} else if f == nil {
				c.Stop(p.user)
			} else {
				go f(c, p.user)
			}
			return nil
		case *tg.PhoneCallDiscarded:
			slog.Info("tg: call discarded", "call_id", a.ID, "reason", fmt.Sprintf("%T", a.Reason), "need_debug", a.NeedDebug, "duration", a.Duration)
			if p = c.find(0, 0, a.ID); p != nil {
				p.end()
			}
			return nil
		case *tg.PhoneCallAccepted:
			p = c.find(0, 0, a.ID)
			if p == nil {
				if q := c.find(a.ParticipantID, 0, 0); q != nil && q.incoming == nil && q.peer.Load() == nil {
					p = q
				}
			}
		case *tg.PhoneCallObj:
			p = c.find(0, 0, a.ID)
			if p != nil && p.incoming == nil {
				return nil
			}
		}
		if p != nil {
			select {
			case p.answer <- v:
			default:
			}
		}
		return nil
	})
	return c
}
func (c *Context) discard(peer *tg.InputPhoneCall) {
	if peer != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_, _ = c.app.MakeRequestCtx(ctx, &tg.PhoneDiscardCallParams{Peer: peer, Reason: &tg.PhoneCallDiscardReasonHangup{}})
	}
}
func (c *Context) Stop(user int64) error {
	c.mu.Lock()
	p := c.calls[user]
	delete(c.calls, user)
	c.mu.Unlock()
	if p == nil {
		return nil
	}
	p.end()
	p.native.Lock()
	if p.created {
		_ = c.binding.Stop(p.key)
		p.created = false
	}
	p.native.Unlock()
	c.discard(p.peer.Load())
	return nil
}
func (c *Context) Close() {
	c.mu.Lock()
	c.closed = true
	var users []int64
	for u := range c.calls {
		users = append(users, u)
	}
	c.mu.Unlock()
	for _, u := range users {
		c.Stop(u)
	}
	c.binding.Free()
}

var ended = errors.New("Telegram call ended")

func (c *Context) SendExternalFrame(user int64, d nt.StreamDevice, b []byte, f nt.FrameData) error {
	p := c.find(user, 0, 0)
	if p == nil {
		return ended
	}
	p.native.Lock()
	defer p.native.Unlock()
	if !p.created {
		return ended
	}
	return c.binding.SendExternalFrame(p.key, d, b, f)
}
func (c *Context) relay(p *call) {
	for {
		select {
		case <-p.done:
			return
		case b := <-p.rx:
			p.native.Lock()
			if p.created {
				if err := c.binding.SendSignalingData(p.key, b); err != nil {
					p.end()
				}
			}
			p.native.Unlock()
		case b := <-p.tx:
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_, err := c.app.MakeRequestCtx(ctx, &tg.PhoneSendSignalingDataParams{Peer: p.peer.Load(), Data: b})
			cancel()
			if err != nil {
				p.end()
			}
		}
	}
}
func (c *Context) Play(ctx context.Context, user int64, desc nt.MediaDescription, inbound bool) (<-chan struct{}, error) {
	var p *call
	if inbound {
		p = c.find(user, 0, 0)
		if p == nil || p.incoming == nil {
			return nil, ended
		}
	} else {
		p = c.reserve(user, nil)
		if p == nil {
			return nil, errors.New("Telegram peer busy")
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-p.done:
			cancel()
		case <-ctx.Done():
		}
	}()
	err := c.connect(ctx, p, desc)
	return p.done, err
}
func (c *Context) connect(ctx context.Context, p *call, desc nt.MediaDescription) error {
	raw, err := c.app.MakeRequestCtx(ctx, &tg.MessagesGetDhConfigParams{RandomLength: 256})
	if err != nil {
		return err
	}
	dh, ok := raw.(*tg.MessagesDhConfigObj)
	if !ok {
		return errors.New("missing DH config")
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	k := p.key
	b := c.binding
	if err = b.CreateP2PCall(k); err != nil {
		return err
	}
	p.created = true
	if err = b.SetStreamSources(k, nt.CaptureStream, desc); err != nil {
		return err
	}
	var hash []byte
	if p.incoming != nil {
		hash = p.incoming.GAHash
	}
	g, err := b.InitExchange(k, nt.DhConfig{G: dh.G, P: dh.P, Random: dh.Random}, hash)
	if err != nil {
		return err
	}
	r, err := nt.GetProtocol()
	if err != nil {
		return err
	}
	proto := &tg.PhoneCallProtocol{UdpP2P: r.UdpP2P, UdpReflector: r.UdpReflector, MinLayer: r.MinLayer, MaxLayer: r.MaxLayer, LibraryVersions: r.Versions}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-p.done:
		return ended
	default:
	}
	if p.incoming == nil {
		u, e := c.app.GetSendableUser(p.user)
		if e != nil {
			return e
		}
		reply, e := c.app.MakeRequestCtx(ctx, &tg.PhoneRequestCallParams{Protocol: proto, UserID: u, GAHash: g, RandomID: int32(tg.GenRandInt())})
		if e != nil {
			return e
		}
		res, ok := reply.(*tg.PhonePhoneCall)
		if !ok {
			return ended
		}
		switch v := res.PhoneCall.(type) {
		case *tg.PhoneCallWaiting:
			p.peer.Store(&tg.InputPhoneCall{ID: v.ID, AccessHash: v.AccessHash})
		case *tg.PhoneCallRequested:
			p.peer.Store(&tg.InputPhoneCall{ID: v.ID, AccessHash: v.AccessHash})
		default:
			return ended
		}
	} else {
		if _, err = c.app.MakeRequestCtx(ctx, &tg.PhoneAcceptCallParams{Peer: p.peer.Load(), GB: g, Protocol: proto}); err != nil {
			return err
		}
	}
	var obj *tg.PhoneCallObj
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-p.done:
		return ended
	case a := <-p.answer:
		switch v := a.(type) {
		case *tg.PhoneCallAccepted:
			if p.peer.Load().ID != v.ID {
				return ended
			}
			auth, e := b.ExchangeKeys(k, v.GB, 0)
			if e != nil {
				return e
			}
			reply, e := c.app.MakeRequestCtx(ctx, &tg.PhoneConfirmCallParams{Peer: p.peer.Load(), GA: auth.GAOrB, KeyFingerprint: auth.KeyFingerprint, Protocol: proto})
			if e != nil {
				return e
			}
			res, ok := reply.(*tg.PhonePhoneCall)
			if !ok {
				return ended
			}
			obj, _ = res.PhoneCall.(*tg.PhoneCallObj)
		case *tg.PhoneCallObj:
			obj = v
			if _, err = b.ExchangeKeys(k, v.GAOrB, v.KeyFingerprint); err != nil {
				return err
			}
		}
	}
	if obj == nil || obj.Protocol == nil {
		return ended
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err = b.ConnectP2P(k, parseRTCServers(obj.Connections), obj.Protocol.LibraryVersions, obj.P2PAllowed, ""); err != nil {
		return err
	}
	if err = b.SetStreamSources(k, nt.PlaybackStream, desc); err != nil {
		return err
	}
	go c.relay(p)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-p.done:
		return ended
	case <-p.connected:
		return ctx.Err()
	}
}
