// Package sonic wraps Bill Cox's Sonic (github.com/waywardgeek/sonic, sonic.c and sonic.h at
// b93885d, Apache-2.0, see LICENSE here): pitch-preserving speed change for speech, used to
// absorb clock drift between Telegram and SIP without dropping or inserting audio.
package sonic

/*
#cgo LDFLAGS: -lm
#include "sonic.h"
*/
import "C"

import "unsafe"

// Stream is a mono or multi-channel 16-bit Sonic stream. Not safe for concurrent use.
type Stream struct{ s C.sonicStream }

func New(rate, channels int) *Stream {
	return &Stream{C.sonicCreateStream(C.int(rate), C.int(channels))}
}

// SetSpeed sets playback speed: 1 passes audio through, above 1 shortens it, below lengthens.
func (s *Stream) SetSpeed(v float32) { C.sonicSetSpeed(s.s, C.float(v)) }

func (s *Stream) Write(pcm []int16) {
	if len(pcm) > 0 {
		C.sonicWriteShortToStream(s.s, (*C.short)(unsafe.Pointer(&pcm[0])), C.int(len(pcm)))
	}
}

// Read drains up to len(dst) processed samples and returns how many it wrote.
func (s *Stream) Read(dst []int16) int {
	if len(dst) == 0 {
		return 0
	}
	return int(C.sonicReadShortFromStream(s.s, (*C.short)(unsafe.Pointer(&dst[0])), C.int(len(dst))))
}

func (s *Stream) Available() int { return int(C.sonicSamplesAvailable(s.s)) }

func (s *Stream) Close() {
	if s.s != nil {
		C.sonicDestroyStream(s.s)
		s.s = nil
	}
}
