// Package time stands in for the standard time package in checked code: the
// clock moves only when the search moves it.
package time

import (
	real "time"

	"github.com/theexperiencecompany/tla-go/rt"
)

type (
	Time       = real.Time
	Duration   = real.Duration
	Month      = real.Month
	Weekday    = real.Weekday
	Location   = real.Location
	ParseError = real.ParseError
)

const (
	Nanosecond  = real.Nanosecond
	Microsecond = real.Microsecond
	Millisecond = real.Millisecond
	Second      = real.Second
	Minute      = real.Minute
	Hour        = real.Hour

	Layout      = real.Layout
	ANSIC       = real.ANSIC
	UnixDate    = real.UnixDate
	RubyDate    = real.RubyDate
	RFC822      = real.RFC822
	RFC822Z     = real.RFC822Z
	RFC850      = real.RFC850
	RFC1123     = real.RFC1123
	RFC1123Z    = real.RFC1123Z
	RFC3339     = real.RFC3339
	RFC3339Nano = real.RFC3339Nano
	Kitchen     = real.Kitchen
	Stamp       = real.Stamp
	StampMilli  = real.StampMilli
	StampMicro  = real.StampMicro
	StampNano   = real.StampNano
	DateTime    = real.DateTime
	DateOnly    = real.DateOnly
	TimeOnly    = real.TimeOnly

	January   = real.January
	February  = real.February
	March     = real.March
	April     = real.April
	May       = real.May
	June      = real.June
	July      = real.July
	August    = real.August
	September = real.September
	October   = real.October
	November  = real.November
	December  = real.December

	Sunday    = real.Sunday
	Monday    = real.Monday
	Tuesday   = real.Tuesday
	Wednesday = real.Wednesday
	Thursday  = real.Thursday
	Friday    = real.Friday
	Saturday  = real.Saturday
)

var (
	UTC   = real.UTC
	Local = real.UTC
)

func Date(y int, m Month, d, h, mi, s, ns int, l *Location) Time {
	return real.Date(y, m, d, h, mi, s, ns, l)
}
func Unix(s, ns int64) Time                    { return real.Unix(s, ns).UTC() }
func UnixMilli(ms int64) Time                  { return real.UnixMilli(ms).UTC() }
func UnixMicro(us int64) Time                  { return real.UnixMicro(us).UTC() }
func Parse(layout, value string) (Time, error) { return real.Parse(layout, value) }
func ParseInLocation(l, v string, loc *Location) (Time, error) {
	return real.ParseInLocation(l, v, loc)
}
func ParseDuration(s string) (Duration, error)    { return real.ParseDuration(s) }
func LoadLocation(name string) (*Location, error) { return real.LoadLocation(name) }
func FixedZone(name string, offset int) *Location { return real.FixedZone(name, offset) }

func Now() Time                    { return rt.Now() }
func Since(t Time) Duration        { return rt.Now().Sub(t) }
func Until(t Time) Duration        { return t.Sub(rt.Now()) }
func Sleep(d Duration)             { rt.Sleep(d) }
func After(d Duration) <-chan Time { return NewTimer(d).C }

type Timer struct {
	C <-chan Time
	t *rt.Timer
}

func NewTimer(d Duration) *Timer {
	c := make(chan Time, 1)
	return &Timer{C: c, t: rt.NewTimer(d, func() { offer(c) })}
}

// offer drops the tick when the last one was not read, as the runtime does.
func offer(c chan Time) {
	select {
	case c <- rt.Now():
	default:
	}
}

func AfterFunc(d Duration, f func()) *Timer { return &Timer{t: rt.AfterFunc(d, f)} }

func (t *Timer) Stop() bool            { return t.t.Stop() }
func (t *Timer) Reset(d Duration) bool { return t.t.Reset(d) }

type Ticker struct {
	C <-chan Time
	t *rt.Timer
	d Duration
}

func NewTicker(d Duration) *Ticker {
	if d <= 0 {
		panic("non-positive interval for NewTicker")
	}
	c := make(chan Time, 1)
	k := &Ticker{C: c, d: d}
	k.t = rt.NewTimer(d, func() {
		offer(c)
		k.t.Reset(k.d)
	})
	return k
}

func Tick(d Duration) <-chan Time { return NewTicker(d).C }

func (k *Ticker) Stop() { k.t.Stop() }
func (k *Ticker) Reset(d Duration) {
	k.d = d
	k.t.Reset(d)
}
