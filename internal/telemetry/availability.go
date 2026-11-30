// Package telemetry provides aggregate measurements for local observability.
package telemetry

import (
	"sync"
	"time"
)

type Availability string

const (
	Unknown           Availability = "no recent observation"
	Responding        Availability = "responded recently"
	Limited           Availability = "temporarily rate limited"
	RateLimitObserved Availability = "recent upstream rate limit"
	Failed            Availability = "recent upstream request failed"
	SignInRequired    Availability = "instagram requested sign-in"
)

// Observations retains only the outcome and time of the most recent signal.
type Observations struct {
	mu      sync.Mutex
	at      time.Time
	outcome Availability
}

func (o *Observations) Record(at time.Time, outcome Availability) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if !at.Before(o.at) {
		o.at, o.outcome = at, outcome
	}
}

func (o *Observations) Recent(now time.Time) Availability {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.at.IsZero() || now.Sub(o.at) >= 5*time.Minute {
		return Unknown
	}
	return o.outcome
}
