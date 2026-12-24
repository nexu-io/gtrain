package policy

import "testing"

func TestTrainCapacityEffective(t *testing.T) {
	c := TrainCapacity{Max: 24, HalveWhen: HalveWhen{Window: 10}}
	pass, fail := true, false
	for _, tc := range []struct {
		name         string
		outcomes     []bool
		limit, faild int
	}{
		{"no history", nil, 24, 0},
		{"one failure", []bool{fail, pass}, 24, 1},
		{"two failures", []bool{fail, pass, fail}, 12, 2},
		{"old failures leave the window", append([]bool{fail, fail}, repeat(pass, 10)...), 24, 0},
		{"window edge", append([]bool{fail}, append([]bool{fail}, repeat(pass, 9)...)...), 24, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			limit, failed := c.Effective(tc.outcomes)
			if limit != tc.limit || failed != tc.faild {
				t.Fatalf("Effective = %d, %d; want %d, %d", limit, failed, tc.limit, tc.faild)
			}
		})
	}
	if limit, _ := (TrainCapacity{Max: 1, HalveWhen: HalveWhen{Window: 2}}).Effective([]bool{false, false}); limit != 1 {
		t.Fatalf("a halved capacity keeps room for one unit, got %d", limit)
	}
}

func TestExplicitZeroFailuresOver(t *testing.T) {
	p, err := Parse([]byte("budgets:\n  train_capacity:\n    max: 8\n    halve_when:\n      failures_over: 0\n"), "policy", true)
	if err != nil {
		t.Fatal(err)
	}
	c := p.Budgets.TrainCapacity
	if c.HalveWhen.Failures() != 0 || c.HalveWhen.Window != 10 {
		t.Fatalf("halve_when %+v", c.HalveWhen)
	}
	if limit, _ := c.Effective([]bool{true, false}); limit != 4 {
		t.Fatalf("one failure with failures_over 0: limit %d, want 4", limit)
	}
	if d := Default().Budgets.TrainCapacity.HalveWhen.Failures(); d != 1 {
		t.Fatalf("default failures_over %d", d)
	}
}

func repeat(v bool, n int) []bool {
	out := make([]bool, n)
	for i := range out {
		out[i] = v
	}
	return out
}
