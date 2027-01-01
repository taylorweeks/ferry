package airplay

import "time"

// pace spreads pictures evenly, without letting more through than it should. A
// screen that draws just as often isn't held up: its pictures pass as they come.
type pace struct {
	every time.Duration
	due   time.Time
}

func newPace(fps int) pace {
	p := pace{every: time.Second / time.Duration(fps)}
	if fps > 30 { // as often as most screens draw, which are never exact
		p.every = p.every * 985 / 1000
	}
	return p
}

// early is how far ahead of its time a picture can be.
func (p *pace) early() time.Duration { return p.every / 4 }

// wait is how long it takes until the next picture is welcome.
func (p *pace) wait(now time.Time) time.Duration { return p.due.Add(-p.early()).Sub(now) }

// late reports if the next picture should have been there.
func (p *pace) late(now time.Time) bool { return now.After(p.due.Add(p.early())) }

func (p *pace) took(now time.Time) {
	if soonest := now.Add(-p.early()); p.due.Before(soonest) {
		p.due = soonest
	}
	p.due = p.due.Add(p.every)
}
