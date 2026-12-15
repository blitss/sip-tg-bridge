package bridge

import (
	"context"
	"fmt"
	"github.com/emiago/diago"
	"github.com/emiago/diago/media"
	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"
	"github.com/pion/rtp"
	"gotgcalls/bridge/endpoints"
	"net"
	"testing"
	"time"
)

// Exercise a real SIP dialog on loopback. Nothing is registered or dialled externally.
func TestLoopback(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	newUA := func() (*diago.Diago, int) {
		sock, e := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if e != nil {
			t.Fatal(e)
		}
		port := sock.LocalAddr().(*net.UDPAddr).Port
		sock.Close()
		ua, e := sipgo.NewUA()
		if e != nil {
			t.Fatal(e)
		}
		t.Cleanup(func() { ua.Close() })
		return diago.NewDiago(ua, diago.WithTransport(diago.Transport{Transport: "udp", BindHost: "127.0.0.1", BindPort: port}), diago.WithMediaConfig(diago.MediaConfig{Codecs: []media.Codec{media.CodecAudioUlaw, media.CodecTelephoneEvent8000}})), port
	}
	receiver, port := newUA()
	caller, _ := newUA()
	event := make(chan error, 1)
	bye := make(chan struct{})
	err := receiver.ServeBackground(ctx, func(d *diago.DialogServerSession) {
		defer close(bye)
		_ = d.Ringing()
		med, e := d.Answer(diago.AnswerOptions{})
		if e != nil {
			event <- e
			return
		}
		defer med.Close()
		_ = med.StopRTP(1, 3*time.Second)
		var pkt rtp.Packet
		buf := make([]byte, 1500)
		r := med.RTPPacketReader.Reader()
		var seq uint16
		var ssrc uint32
		for i := 0; i < 30; i++ {
			if _, e = r.ReadRTP(buf, &pkt); e != nil {
				event <- e
				return
			}
			if i == 0 {
				ssrc = pkt.SSRC
				if pkt.PayloadType != 0 {
					event <- fmt.Errorf("no audio")
					return
				}
			} else if pkt.SSRC != ssrc || pkt.SequenceNumber != seq+1 {
				event <- fmt.Errorf("inconsistent RTP")
				return
			}
			seq = pkt.SequenceNumber
			if pkt.PayloadType == 101 {
				var digit media.DTMFEvent
				if media.DTMFDecode(pkt.Payload, &digit) == nil && digit.EndOfEvent && digit.Event == 11 {
					event <- nil
					select {
					case <-d.Context().Done():
					case <-ctx.Done():
					}
					return
				}
			}
		}
		event <- fmt.Errorf("no #")
	})
	if err != nil {
		t.Fatal(err)
	}
	if err = caller.ServeBackground(ctx, func(*diago.DialogServerSession) {}); err != nil {
		t.Fatal(err)
	}
	d, err := caller.NewDialog(sip.Uri{User: "101", Host: "127.0.0.1", Port: port}, diago.NewDialogOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	med, err := d.Invite(ctx, diago.InviteClientOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer med.Close()
	if err = d.Ack(ctx); err != nil {
		t.Fatal(err)
	}
	ep, err := endpoints.NewSipEndpoint(med, endpoints.SIPMediaConfig{})
	if err != nil {
		t.Fatal(err)
	}
	w, err := med.AudioWriterDTMF()
	if err != nil {
		t.Fatal(err)
	}
	if err = ep.Sink.WriteRaw(make([]byte, 160)); err != nil {
		t.Fatal(err)
	}
	if err = ep.Sink.Tone(w.WriteDTMF, '#'); err != nil {
		t.Fatal(err)
	}
	select {
	case e := <-event:
		if e != nil {
			t.Fatal(e)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err = d.Hangup(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-bye:
	case <-ctx.Done():
		t.Fatal("no BYE")
	}
}
