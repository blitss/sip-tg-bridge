package ubot

import (
	nt "gotgcalls/third_party/ntgcalls"
	"testing"
)

func TestProtocol(t *testing.T) {
	p, e := nt.GetProtocol()
	if e != nil || len(p.Versions) == 0 {
		t.Fatal(p, e)
	}
	t.Log(p)
	b := nt.NTgCalls()
	defer b.Free()
	if e = b.CreateP2PCall(42); e != nil {
		t.Fatal(e)
	}
	if e = b.SetStreamSources(42, nt.CaptureStream, nt.MediaDescription{Microphone: &nt.AudioDescription{MediaSource: nt.MediaSourceExternal, SampleRate: 48000, ChannelCount: 1, KeepOpen: true}}); e != nil {
		t.Fatal(e)
	}
	if e = b.Stop(42); e != nil {
		t.Fatal(e)
	}
}
func TestLateCallback(t *testing.T) {
	c := &Context{calls: map[int64]*call{}}
	a := c.reserve(5, nil)
	if c.reserve(5, nil) != nil {
		t.Fatal("reused call")
	}
	c.Stop(5)
	b := c.reserve(5, nil)
	if c.find(0, a.key, 0) != nil || a.key == b.key {
		t.Fatal("late callback")
	}
	for range 130 {
		b.queue(b.rx, nil)
	}
	select {
	case <-b.done:
	default:
		t.Fatal("overflow")
	}
}
