package sonic

import (
	"math"
	"testing"
)

// Speed changes the duration by its inverse and leaves speed 1 untouched.
func TestSpeedChangesDuration(t *testing.T) {
	const rate = 48000
	in := make([]int16, rate) // 1s of a 150Hz voiced tone
	for i := range in {
		in[i] = int16(8000 * math.Sin(2*math.Pi*150*float64(i)/rate))
	}
	for _, speed := range []float32{1, 1.1, 0.9} {
		s := New(rate, 1)
		s.SetSpeed(speed)
		out, buf := 0, make([]int16, 4096)
		for i := 0; i < len(in); i += 960 {
			s.Write(in[i:min(i+960, len(in))])
			for n := s.Read(buf); n > 0; n = s.Read(buf) {
				out += n
			}
		}
		s.Close()
		want := float64(len(in)) / float64(speed)
		if math.Abs(float64(out)-want) > 0.05*want {
			t.Fatalf("speed %v: %d samples out, want about %.0f", speed, out, want)
		}
	}
}
