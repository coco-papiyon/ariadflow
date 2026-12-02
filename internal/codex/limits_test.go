package codex

import (
	"testing"
	"time"
)

func TestRateLimitRecoveryNeedsTheBlockedWindows(t *testing.T) {
	now := time.Now()
	reset := now.Add(2 * time.Minute).Truncate(time.Second)
	window := func(used float64) *Window { return &Window{Used: &used, Minutes: new(300), Reset: new(reset.Unix())} }
	bucket := Bucket{ID: "codex", Reached: "rate_limit_reached", Primary: window(100), Secondary: window(100)}
	usage := Usage{Account: "fixture", Buckets: map[string]Bucket{bucket.ID: bucket}}
	limit := DetectLimit(usage, now)
	if limit == nil || limit.Windows != 3 || !limit.ResetAt.Equal(reset) {
		t.Fatalf("limit: %+v", limit)
	}
	usage.Buckets["other"] = Bucket{ID: "other", Reached: bucket.Reached, Primary: window(100)}
	if DetectLimit(usage, now) != nil {
		t.Fatal("ambiguous limits were accepted")
	}
	bucket.Reached = ""
	bucket.Primary = window(1)
	usage.Buckets[bucket.ID] = bucket
	if Recovered(usage, *limit) {
		t.Fatal("another quota window remains exhausted")
	}
	bucket.Secondary = nil
	usage.Buckets[bucket.ID] = bucket
	if Recovered(usage, *limit) {
		t.Fatal("missing exhausted quota window was considered recovered")
	}
	bucket.Secondary = window(25)
	usage.Buckets[bucket.ID] = bucket
	if !Recovered(usage, *limit) {
		t.Fatal("the original quota was eligible to recover")
	}
}

func TestRateLimitPollSchedule(t *testing.T) {
	now := time.Now()
	reset := now.Add(time.Minute)
	for failures, minutes := range []int{1, 5, 10, 20, 30, 30, 30} {
		if next := NextCheck(now, failures, reset); !next.Equal(now.Add(time.Duration(minutes) * time.Minute)) {
			t.Fatalf("%d failures: %v", failures, next.Sub(now))
		}
	}
	if next := NextCheck(now, 0, now); !next.Equal(now.Add(5 * time.Minute)) {
		t.Fatalf("expired reset changed the next check: %v", next)
	}
}
