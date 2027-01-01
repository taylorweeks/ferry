package airplay

import "time"

// pace picks the drawings of the screen that become pictures: evenly, and not
// more than it should. It goes by when the screen was drawn. A screen that
// draws just as often isn't held up, and of a faster one it skips some.
//
// A picture can be an eighth of its interval early. So after one, the next is
// welcome three quarters of an interval later. That's well between two drawings
// of a screen that is just as fast as the pictures, or twice as fast.
type pace struct {
	every time.Duration
	due   time.Time
	last  time.Time // when there was a picture, new or not
}

func newPace(fps int) pace {
	p := pace{every: time.Second / time.Duration(fps)}
	if fps > 30 { // as often as most screens draw, which are never exact
		p.every = p.every * 985 / 1000
	}
	return p
}

// welcome reports if something that was drawn then should be a picture.
func (p *pace) welcome(drawn time.Time) bool { return !drawn.Before(p.due.Add(-p.every / 8)) }

// overdue reports if a drawing that came too early should be used after all,
// because no other came after it.
func (p *pace) overdue(now time.Time) bool { return now.After(p.due.Add(p.every / 3)) }

// late reports if the screen hasn't changed for longer than usual.
func (p *pace) late(now time.Time) bool { return now.Sub(p.last) > p.every*3/2 }

func (p *pace) took(drawn time.Time) {
	if soonest := drawn.Add(-p.every / 8); p.due.Before(soonest) {
		p.due = soonest
	}
	p.due = p.due.Add(p.every)
	p.last = drawn
}

// repeated notes that the last picture was used again. A new one can still
// come at any time.
func (p *pace) repeated(now time.Time) { p.last = now }
