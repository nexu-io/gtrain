package lifecycle

import "time"

// SetReviewPoll makes runs look for their L1 verdict every d.
func SetReviewPoll(d time.Duration) { reviewPoll = d }
