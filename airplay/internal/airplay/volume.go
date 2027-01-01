package airplay

import (
	"encoding/binary"
	"fmt"
	"log"
	"math"
	"sync/atomic"
)

// A TV's volume goes from volumeLowest to 0 dB, which people see as 0 to 100.

func percentOf(db float64) int {
	if math.IsNaN(db) {
		return 100
	}
	return int(math.Round(100 * min(max(1-db/volumeLowest, 0), 1)))
}

func decibels(percent int) float64 {
	if percent <= 0 {
		return volumeMuted
	}
	return volumeLowest * (1 - float64(min(percent, 100))/100)
}

// levels is how loud the sound is.
type levels struct {
	percent atomic.Int32
	quieter atomic.Uint64 // what Ferry multiplies the sound by, as float bits; 0 leaves it alone
}

func (l *levels) start(db float64) { l.percent.Store(int32(percentOf(db))) }

// Volume is how loud the TV plays, from 0 to 100.
func (s *MirrorSession) Volume() int { return int(s.level.percent.Load()) }

// SetVolume changes the TV's own volume, as a phone does. If the TV won't have
// that, Ferry makes the sound itself quieter.
func (s *MirrorSession) SetVolume(percent int) {
	percent = min(max(percent, 0), 100)
	db := decibels(percent)
	s.level.percent.Store(int32(percent))
	_, _, err := s.client.requestWithin(volumeTimeout, "SET_PARAMETER", s.uri, "text/parameters", fmt.Appendf(nil, "volume: %.6f\r\n", db), nil)
	quieter := uint64(0)
	if err != nil {
		log.Print("the TV's volume: ", err)
		quieter = math.Float64bits(math.Pow(10, db/20))
	}
	s.level.quieter.Store(quieter)
}

func (l *levels) apply(pcm []byte) {
	bits := l.quieter.Load()
	if bits == 0 {
		return
	}
	by := math.Float64frombits(bits)
	for i := 0; i+1 < len(pcm); i += 2 {
		v := float64(int16(binary.LittleEndian.Uint16(pcm[i:]))) * by
		binary.LittleEndian.PutUint16(pcm[i:], uint16(int16(math.Round(v))))
	}
}
