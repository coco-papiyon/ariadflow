// Package codex reads ChatGPT rate limits and runs structured App Server turns.
package codex

import (
	"crypto/sha256"
	"fmt"
	"math"
	"time"
)

type Window struct {
	Used    *float64 `json:"usedPercent"`
	Minutes *int     `json:"windowDurationMins"`
	Reset   *int64   `json:"resetsAt"`
}

type Bucket struct {
	ID        string  `json:"limitId"`
	Name      string  `json:"limitName"`
	Primary   *Window `json:"primary"`
	Secondary *Window `json:"secondary"`
	Reached   string  `json:"rateLimitReachedType"`
}

type Usage struct {
	Account string
	Buckets map[string]Bucket
}

type Limit struct {
	ID      string    `json:"limit_id"`
	Account string    `json:"account_fingerprint,omitempty"`
	ResetAt time.Time `json:"reset_at"`
	// Bits 1 and 2 mark the primary and secondary windows observed at the limit.
	Windows int `json:"windows,omitempty"`
}

type rateResponse struct {
	Default *Bucket           `json:"rateLimits"`
	Buckets map[string]Bucket `json:"rateLimitsByLimitId"`
}

func (r rateResponse) usage(account string) Usage {
	buckets := make(map[string]Bucket)
	for id, b := range r.Buckets {
		if id != "" && id == b.ID {
			buckets[id] = b
		}
	}
	if r.Buckets == nil && r.Default != nil && r.Default.ID != "" {
		buckets[r.Default.ID] = *r.Default
	}
	return Usage{Account: account, Buckets: buckets}
}

func accountKey(kind, email string) string {
	if email == "" {
		return ""
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(kind+"\x00"+email)))
}

func valid(w *Window) bool {
	return w != nil && w.Used != nil && !math.IsNaN(*w.Used) && !math.IsInf(*w.Used, 0) && *w.Used >= 0 &&
		w.Minutes != nil && *w.Minutes > 0 && w.Reset != nil && *w.Reset > 0
}

func DetectLimit(usage Usage, now time.Time) *Limit {
	var result *Limit
	for id, b := range usage.Buckets {
		if b.Reached != "rate_limit_reached" || id == "" || b.ID != id {
			continue
		}
		var mask int
		var reset time.Time
		for i, w := range []*Window{b.Primary, b.Secondary} {
			if valid(w) && *w.Used >= 100 && time.Unix(*w.Reset, 0).After(now) {
				mask |= 1 << i
				t := time.Unix(*w.Reset, 0).UTC()
				if reset.IsZero() || t.Before(reset) {
					reset = t
				}
			}
		}
		if mask == 0 {
			continue
		}
		if result != nil {
			return nil
		}
		result = &Limit{ID: id, Account: usage.Account, ResetAt: reset, Windows: mask}
	}
	return result
}

func Recovered(usage Usage, limit Limit) bool {
	if limit.Account != "" && limit.Account != usage.Account {
		return false
	}
	b, ok := usage.Buckets[limit.ID]
	if !ok || b.ID != limit.ID || b.Reached != "" {
		return false
	}
	n := 0
	for i, w := range []*Window{b.Primary, b.Secondary} {
		if w == nil && limit.Windows&(1<<i) == 0 {
			continue
		}
		if !valid(w) || *w.Used >= 100 {
			return false
		}
		n++
	}
	return n > 0
}

func NextCheck(now time.Time, failures int, reset time.Time) time.Time {
	delay := 5 * time.Minute
	if failures > 0 {
		delay = min(30*time.Minute, delay<<min(3, failures-1))
	}
	next := now.Add(delay)
	if failures == 0 && reset.After(now) && reset.Before(next) {
		return reset
	}
	return next
}
