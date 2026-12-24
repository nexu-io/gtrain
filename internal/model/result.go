package model

import (
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"time"
)

// Result is the three-valued outcome of the judge and of every receipt.
type Result string

const (
	PASS    Result = "PASS"    // all required evidence present and passing
	FAIL    Result = "FAIL"    // at least one piece of evidence failed
	UNKNOWN Result = "UNKNOWN" // evidence missing, stale, or bound to other content
)

// Exit codes shared by every command.
const (
	ExitOK      = 0  // success / PASS
	ExitFail    = 1  // FAIL, or an operation failed
	ExitUnknown = 2  // UNKNOWN: insufficient evidence; the output says what to run
	ExitUsage   = 64 // usage error or refusal (e.g. a legacy-managed train)
)

// Valid reports whether r is one of the three results.
func (r Result) Valid() bool { return r == PASS || r == FAIL || r == UNKNOWN }

// ExitCode maps a result to its exit code.
func (r Result) ExitCode() int {
	switch r {
	case PASS:
		return ExitOK
	case FAIL:
		return ExitFail
	default:
		return ExitUnknown
	}
}

// Worst aggregates results: any FAIL → FAIL, else any UNKNOWN → UNKNOWN,
// else PASS. No results at all is UNKNOWN: there is no basis to pass.
func Worst(rs ...Result) Result {
	if len(rs) == 0 {
		return UNKNOWN
	}
	out := PASS
	for _, r := range rs {
		switch {
		case r == FAIL:
			return FAIL
		case r != PASS:
			out = UNKNOWN
		}
	}
	return out
}

// NewID returns a UUIDv7 (RFC 9562): 48-bit Unix milliseconds, then random
// bits from crypto/rand, so IDs sort by creation time.
func NewID() string {
	return newIDAt(time.Now())
}

func newIDAt(t time.Time) string {
	var b [16]byte
	if _, err := rand.Read(b[6:]); err != nil {
		panic(fmt.Sprintf("model: crypto/rand: %v", err))
	}
	var ms [8]byte
	binary.BigEndian.PutUint64(ms[:], uint64(t.UnixMilli()))
	copy(b[0:6], ms[2:8])
	b[6] = (b[6] & 0x0f) | 0x70 // version 7
	b[8] = (b[8] & 0x3f) | 0x80 // RFC 9562 variant
	h := hex.EncodeToString(b[:])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

// DerivedID is the deterministic ID of the n-th (1-based) event a rule
// derived from cause, so a replay diff can match derived events by ID.
func DerivedID(cause, ruleID string, n int) string {
	return fmt.Sprintf("%s/%s/%d", cause, ruleID, n)
}
